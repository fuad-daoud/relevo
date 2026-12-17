package relevo

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// chainMembersOf is the members name's chain has when it runs def.
func chainMembersOf(rt Runtime, name string, def workflow.Definition) ([]chainMember, error) {
	actors := rt.RoleRegistry().WorkflowActors()
	planned, err := chain.MemberNames(name, def, actors)
	if err != nil {
		return nil, err
	}
	return chainWorkflowMembers(def, planned, chain.WriterKeeper(def, workflow.UsedActors(def), actors)), nil
}

// chainPinsHaveMembers refuses a pin for a part the chain does not run, which
// would otherwise be dropped without a word.
func chainPinsHaveMembers(name string, members []chainMember, pins map[string]string) error {
	for part := range pins {
		if !slices.ContainsFunc(members, func(m chainMember) bool { return m.part == part }) {
			return refusal.New("chain %s has no %s member to pin", name, part)
		}
	}
	return nil
}

// chainNamedPins is the pins by part a sender gave as the actors whose first
// candidate a person named.
func chainNamedPins(name string, members []chainMember, rounds remote.ChainRoundSettings, named []string) (map[string]string, error) {
	pins := map[string]string{}
	for _, actor := range named {
		i := slices.IndexFunc(members, func(m chainMember) bool { return m.actor == actor })
		if i < 0 || len(rounds[actor].Candidates) == 0 {
			return nil, refusal.New("chain %s has no %.64s member to pin", name, actor)
		}
		pins[members[i].part] = rounds[actor].Candidates[0].Ref().String()
	}
	return pins, nil
}

// chainResumeRounds is what the resumed chain's rounds run with: what the sender
// sent, or this machine's config as it is now. The returned runtime runs with
// it, so nothing a later part of the resume resolves reads the old settings or
// the host's.
func chainResumeRounds(rt Runtime, c db.ChainRow, plan chainResumePlan, opts ResumeOptions) (Runtime, chainResumePlan, error) {
	given := workflow.Given{Plans: len(plan.before.Iter["plans"].Items) > 0}
	var err error
	if opts.Rounds != nil {
		if err := checkRoundsCover(plan.def, opts.Rounds); err != nil {
			return rt, plan, err
		}
		plan.rounds, plan.set = opts.Rounds, chainSettingsOfParams(plan.def)
		if rt, err = rt.withChainRounds(plan.rounds); err != nil {
			return rt, plan, err
		}
		return rt, plan, chainValidateSent(rt, plan.def, given)
	}
	if len(plan.params) > 0 {
		if err := chainValidateWorkflow(rt, plan.def, given); err != nil {
			return rt, plan, err
		}
	}
	kept, writer, err := chainKeptPins(rt, c)
	if err != nil {
		return rt, plan, err
	}
	if err := chainResumeActorsExist(rt, c, plan.def); err != nil {
		return rt, plan, err
	}
	members, err := chainMembersOf(rt, c.Name, plan.def)
	if err != nil {
		return rt, plan, err
	}
	if plan.rounds, err = buildChainRounds(rt, plan.def, chainPinsByActor(opts.Candidates, members), kept); err != nil {
		return rt, plan, err
	}
	if writer.Builder.Remote() {
		if err := checkWriterToSend(plan.rounds, writer.WriterRole(), plan.def, c.Repo); err != nil {
			return rt, plan, err
		}
	}
	rt, err = rt.withChainRounds(plan.rounds)
	return rt, plan, err
}

// chainKeptPins is the candidates a person named for the chain's members before,
// by actor, and the chain's builder member. A member another machine owns is
// refused: what it runs with is its owner's to say, never this host's config.
func chainKeptPins(rt Runtime, c db.ChainRow) (map[string]string, store.Binding, error) {
	rows, err := rt.Store.ChainMembers(c.Name)
	if err != nil {
		return nil, store.Binding{}, err
	}
	kept := map[string]string{}
	var writer store.Binding
	for _, row := range rows {
		b, err := rt.Store.Load(row.Binding)
		if memberGone(err) {
			continue
		}
		if err != nil {
			return nil, writer, err
		}
		if b.Name == c.Builder {
			if writer = b; b.Owner != "" {
				return nil, writer, refusal.New("chain %s belongs to another machine; resume it there", c.Name)
			}
		}
		if b.BuilderPinned {
			kept[chain.FlowActorName(row.Actor)] = b.BuilderCandidate
		}
	}
	return kept, writer, nil
}

// chainResumeActorsExist refuses a resume while an actor the chain can reach is
// gone from the config, naming the flag that gives it another.
func chainResumeActorsExist(rt Runtime, c db.ChainRow, def workflow.Definition) error {
	parts := chain.DefaultParts(def)
	builder := workflow.RenderParams(def, "{{params.builder}}")
	for _, actor := range workflow.UsedActors(def) {
		if _, ok := rt.RoleRegistry().Role(actor); ok {
			continue
		}
		part := actor
		if p, ok := parts[actor]; ok {
			part = p
		} else if actor == builder {
			part = chain.MemberBuilder
		}
		return refusal.Classed(resolve.ErrUnknownRole, fmt.Sprintf("actor %q of chain %s is not in this machine's config, so resume with another: relevo chain --resume --name %s %s",
			actor, c.Name, c.Name, chainDeletedActorFlag(part)))
	}
	return nil
}

// checkWriterToSend refuses what the server of a writer placed on it would
// refuse at its next round, and this machine's directories.
func checkWriterToSend(rounds remote.ChainRoundSettings, actor string, def workflow.Definition, repo string) error {
	s := rounds[actor]
	s.Check, s.Repairs = chain.SingleCheckCommand(def), 0
	_, err := EncodeRoundSettings(s, repo)
	return err
}

// chainResumeRefreshMembers gives every member the resume did not already
// rebuild what the new settings say: its tier, and another candidate or login when
// the one it has is no longer in its actor's settings.
func chainResumeRefreshMembers(ctx context.Context, rt Runtime, tx *store.Tx, row db.ChainRow, plan chainResumePlan, snap *chainResumeSnapshot) error {
	members, err := chainMembersOf(rt, row.Name, plan.def)
	if err != nil {
		return err
	}
	for _, m := range members {
		b, err := tx.Load(m.name)
		if memberGone(err) {
			continue
		}
		if err != nil {
			return err
		}
		if _, done := snap.swapped[m.name]; done || slices.Contains(snap.added, m.name) {
			continue
		}
		next, err := chainResumeRefreshed(ctx, rt, m, b, row, plan)
		if err != nil {
			return err
		}
		sameRunner := next.BuilderCandidate == b.BuilderCandidate && next.BuilderAccount == b.BuilderAccount
		if sameRunner && next.Tier == b.Tier {
			continue
		}
		if !sameRunner {
			if err := resumeOpenRoundRefusal(tx, row, m.name); err != nil {
				return err
			}
		}
		snap.recordSwapped(b)
		if err := tx.Save(next); err != nil {
			return err
		}
	}
	return nil
}

func chainResumeRefreshed(ctx context.Context, rt Runtime, m chainMember, b store.Binding, row db.ChainRow, plan chainResumePlan) (store.Binding, error) {
	own := rt.forRound(b)
	ref, perr := candidate.ParseRef(b.BuilderCandidate)
	_, listed := own.Candidates.NameFor(b.BuilderCandidate)
	listed = listed && perr == nil
	// The login of a member on a server is that server's.
	login := b.BuilderAccount == "" || b.Builder.Remote()
	if listed && !login {
		_, login = accountByName(own.Accounts.Pool(account.Kind(ref.Harness), ref.Provider), b.BuilderAccount)
	}
	pin := ""
	if listed && (login || b.BuilderPinned) {
		pin = b.BuilderCandidate
	}
	if b.Serve != nil {
		pick, err := servedActorPick(rt, m.actor, pin)
		kept := listed && login
		if errors.Is(err, resolve.ErrCandidateCannotRun) && !b.BuilderPinned {
			kept = false
			pick, err = servedActorPick(rt, m.actor, "")
		}
		if err != nil {
			return b, err
		}
		if kept {
			b.Tier = pick.tier
			return b, nil
		}
		return overlayServedSwapBinding(b, m, pick), nil
	}
	if listed && login {
		c, err := own.Candidates.Resolve(b.BuilderCandidate)
		if err != nil {
			return b, err
		}
		tier, err := chainMemberTier(rt, m, c)
		b.Tier = string(tier)
		return b, err
	}
	built, err := chainRepickedMember(ctx, rt, m, b, row, plan, pin)
	if err != nil {
		return b, err
	}
	if b.Builder.Remote() {
		// Its server picks from the list each round brings; this is the record of
		// the first in it.
		b.Builder.Kind = built.Builder.Kind
		b.BuilderCandidate, b.BuilderPinned, b.Tier = built.BuilderCandidate, built.BuilderPinned, built.Tier
		return b, nil
	}
	return overlaySwapBinding(b, built, m), nil
}

// chainRepickedMember is the binding m would be created with now, beside b's
// tree, on pin or on the first candidate that can run.
func chainRepickedMember(ctx context.Context, rt Runtime, m chainMember, b store.Binding, row db.ChainRow, plan chainResumePlan, pin string) (store.Binding, error) {
	res, err := chainResolveActors(rt, []chainMember{m}, nil, map[string]string{m.part: pin})
	if err != nil {
		return b, err
	}
	base := chainBase{
		cwd: b.CWD, mastermind: b.MasterMind, mastermindID: row.MasterMindID,
		repo: b.Repo, repoRef: b.RepoRef, feature: row.Feature, ticket: row.Ticket,
		subdir: b.Subdir, worktree: b.CWD,
	}
	built, err := chainBuildMembers(ctx, rt, []chainMember{m}, res, base, plan.set, row.Plans)
	if err != nil {
		return b, err
	}
	return built[0], nil
}
