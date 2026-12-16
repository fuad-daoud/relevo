package relevo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// chainMaxNameLen is the longest chain name: the longest member suffix is
// "-plan", so a name that would push a member past store.ValidName's cap is
// refused rather than truncated.
const chainMaxNameLen = store.MaxAgentNameLen - len("-plan")

// ChainOptions is what one `relevo chain` start was asked for.
type ChainOptions struct {
	// Name is the chain's name, and its builder member's; it must leave room
	// for the longest member suffix.
	Name string
	// Plans are the ordered source paths, at least one; each is readable,
	// non-empty, and copied into the chain's directory at start.
	Plans []string
	// BuilderActor names the actor the builder member runs: --builder-actor,
	// or the repository entry's builder_actor when the flag is empty. It
	// stays a field so the member's writer check is the one call every
	// part's shape goes through.
	BuilderActor string
	// Feature, NoFeature and Ticket label every member, exactly as on bind.
	// Exactly one of Feature/NoFeature is required.
	Feature   string
	NoFeature bool
	Ticket    string
	// Base is the commit or ref the builder is cut from; "" is HEAD.
	Base string
	// Gate is the builder member's acceptance command, exactly as bind's --gate;
	// "" falls back to policy.gate.default when the builder role checks.
	Gate string
	// NoGate opts the builder member out of policy.gate.default; it wins over
	// Gate, exactly as bind's --no-gate.
	NoGate bool
	// Cleanup is the chain's cleanup command, from --cleanup; "" takes the
	// repository entry's cleanup, and no entry takes no cleanup.
	Cleanup string
	// NoCleanup runs no cleanup even when the repository entry names one; it
	// wins over Cleanup, exactly as --no-gate wins over --gate.
	NoCleanup bool
	// CleanupAfter is when the cleanup runs -- round, chain or both; "" takes
	// the repository entry's cleanup_after, defaulting to chain.
	CleanupAfter string
	// Regate is the builder member's repair-round budget after a failing gate;
	// nil takes policy.gate.regate.
	Regate *int
	// MaxCorrections overrides policy.chain.max_corrections; nil takes it.
	MaxCorrections *int
	// ReviewerActor, PlannerActor and SecurityActor override the matching
	// policy.chain settings; "" takes them.
	ReviewerActor, PlannerActor, SecurityActor string
	// Security overrides policy.chain.security; nil takes it.
	Security *bool
	// MasterMindID is the caller's --mastermind value; "" resolves this
	// session's mastermind.
	MasterMindID string
	// Server runs the whole chain on this server's daemon, so it continues
	// when this machine is off. "" starts the chain locally.
	Server string
	// Workflow names the workflow the chain runs, default or direct-fix; "" is
	// the default.
	Workflow string
	// Params overrides the workflow's params, keyed by param name; they win
	// over every old flag and the policy.
	Params map[string]string
	// Candidates pins one candidate per chain member, keyed by part; a part
	// without a pin resolves by the policy pick. A pin that does not serve
	// the member's actor refuses the start before anything is created.
	Candidates map[string]string
	// DryRun resolves and validates the workflow and prints its graph without
	// starting anything.
	DryRun bool
}

// ChainResult is what a start produced: the chain row, its members in part
// order, and how many plans it holds.
type ChainResult struct {
	Chain   db.ChainRow
	Members []store.Binding
	Plans   int
	// Check is the builder member's resolved acceptance command; "" means none.
	Check string
	// CheckSource names the tier that supplied Check -- "--gate", "repo
	// setting" or "policy.gate.default". "" leaves the line without a
	// parenthetical, the shape a result read back off a mirror prints.
	CheckSource string
	// Cleanup is the chain's resolved cleanup command; "" means none.
	Cleanup string
	// CleanupSource names the tier that supplied Cleanup -- "--cleanup", a
	// "--param cleanup_..." override, "repo setting" or "workflow". "" leaves
	// the line without a parenthetical.
	CleanupSource string
	// CleanupAfter is when the cleanup runs -- round, chain or both. "" means
	// no cleanup runs.
	CleanupAfter string
	// CleanupWarning names a server that cannot run the chain's cleanup: the
	// chain runs without it. "" means no warning.
	CleanupWarning string
	// ManualRound is the newer builder round a resume reviewed; 0 means the
	// resume re-ran the halted step instead.
	ManualRound int
}

// chainMember is one part of a chain: which part it fills, the binding name it
// gets, the actor it runs and the shape that actor must have.
type chainMember struct {
	part   string
	name   string
	actor  string
	shape  string
	writer bool
}

// chainBase is everything the members share, resolved once before the cut.
type chainBase struct {
	cwd          string
	subdir       string
	mastermind   store.Endpoint
	mastermindID string
	repo         string
	repoRef      *store.RepoRef
	feature      string
	ticket       string
	worktree     string
	branch       string
	commit       string
	baseRef      string
}

// chainStartPlan is everything a start resolved before anything existed.
type chainStartPlan struct {
	settings     chain.Settings
	repo         string
	ticket       string
	bodies       [][]byte
	members      []chainMember
	resolutions  map[string]resolve.Resolution
	remote       *chainRemotePlan
	mastermind   store.Endpoint
	mastermindID string
}

// ChainStart starts a local chain: it validates everything before anything
// exists, cuts the builder's worktree, creates the members and the chain row
// atomically, copies the plans into the chain's directory and hands plan 1 to
// the builder.
//
// A failed handover leaves the chain row and the members in place; the
// builder member is then NEEDS YOU.
//
// Errors: a validation refusal, ErrGitRequired, git.ErrBranchExists,
// ErrNoMasterMindSession, or a wrapped git, store or send failure.
func ChainStart(ctx context.Context, rt Runtime, opts ChainOptions) (ChainResult, error) {
	def, err := ChainWorkflow(opts.Workflow)
	if err != nil {
		return ChainResult{}, err
	}
	return chainStartDefinition(ctx, rt, opts, def)
}

// chainStartDefinition starts a chain that runs def, here or on the server the
// options name.
func chainStartDefinition(ctx context.Context, rt Runtime, opts ChainOptions, def workflow.Definition) (ChainResult, error) {
	if opts.Server != "" {
		return chainStartServer(ctx, rt, opts, def)
	}
	return chainStartWorkflow(ctx, rt, opts, def)
}

// ChainWorkflow is the workflow --workflow names; no name is the default. A name
// that is not shipped is refused naming the ones that are.
func ChainWorkflow(name string) (workflow.Definition, error) {
	if name == "" {
		return workflow.Default(), nil
	}
	def, ok := workflow.Shipped(name)
	if !ok {
		return workflow.Definition{}, chainUnknownWorkflow(name)
	}
	return def, nil
}

// chainUnknownWorkflow is the refusal of a workflow that is not shipped.
func chainUnknownWorkflow(name string) error {
	return refusal.New("there is no workflow %q; the workflows are %s", name, strings.Join(workflow.ShippedNames(), " and "))
}

// chainRollback removes what a failed start created: the worktree and the
// branch the cut made. A failure here is ignored, exactly as add's rollback
// ignores one.
func chainRollback(ctx context.Context, rt Runtime, repo, worktree, branch string) {
	if rt.Git == nil {
		return
	}
	_ = rt.Git.RemoveWorktree(ctx, repo, worktree, true)
	_ = rt.Git.DeleteBranch(ctx, repo, branch)
}

// chainSettings resolves the chain's settings: a flag beats the repository
// entry, and the entry beats the policy default. checks is the builder
// role's own check flag, deciding whether an unset gate flag takes the
// repository's own gate or policy's gate.default, exactly as a lone binding
// resolves it. repo is the chain repository's own settings; its zero value
// leaves the old two tiers standing. The security actor has no repository
// tier, so a flag still beats the policy default there directly.
func chainSettings(pol policy.Policy, opts ChainOptions, checks bool, repo RepoSettings) chain.Settings {
	set := chain.Settings{
		MaxCorrections: pol.ChainMaxCorrections(),
		ReviewerActor:  pol.ChainReviewerActor(),
		PlannerActor:   pol.ChainPlannerActor(),
		SecurityActor:  pol.ChainSecurityActor(),
		Security:       pol.ChainSecurityOn(),
		Gate:           resolveGateFor(opts.Gate, opts.NoGate, pol, checks, repo).Command,
		Regate:         ResolveRegate(opts.Regate, pol),
	}
	if repo.ReviewerActor != "" {
		set.ReviewerActor = repo.ReviewerActor
	}
	if repo.PlannerActor != "" {
		set.PlannerActor = repo.PlannerActor
	}
	if opts.MaxCorrections != nil {
		set.MaxCorrections = *opts.MaxCorrections
	}
	if opts.ReviewerActor != "" {
		set.ReviewerActor = opts.ReviewerActor
	}
	if opts.PlannerActor != "" {
		set.PlannerActor = opts.PlannerActor
	}
	if opts.SecurityActor != "" {
		set.SecurityActor = opts.SecurityActor
	}
	if opts.Security != nil {
		set.Security = *opts.Security
	}
	return set
}

// chainValidate refuses a name or a feature choice before anything exists.
func chainValidate(opts ChainOptions) error {
	if err := store.ValidName(opts.Name); err != nil {
		return refusal.New("%v", err)
	}
	if len(opts.Name) > chainMaxNameLen {
		return refusal.New("chain name %q exceeds %d characters (the longest member suffix is -plan)", opts.Name, chainMaxNameLen)
	}
	if err := RequireFeatureChoice(opts.Feature, opts.NoFeature, false); err != nil {
		return err
	}
	if opts.Feature != "" {
		if err := store.ValidFeature(opts.Feature); err != nil {
			return err
		}
	}
	return nil
}

// chainTicket parses --ticket once against the caller's repository, exactly as
// bind and add do.
func chainTicket(ctx context.Context, rt Runtime, raw, repo string) (string, error) {
	if raw == "" {
		return "", nil
	}
	return parseTicket(raw, captureRepo(ctx, rt, repo))
}

// chainPlanBodies reads every plan and refuses an empty or unreadable one.
func chainPlanBodies(paths []string) ([][]byte, error) {
	if len(paths) == 0 {
		return nil, refusal.New("a chain needs at least one --plan <file>")
	}
	bodies := make([][]byte, len(paths))
	for i, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil {
			return nil, refusal.New("read plan %s: %v", path, err)
		}
		if len(bytes.TrimSpace(body)) == 0 {
			return nil, refusal.New("plan %s is empty", path)
		}
		bodies[i] = body
	}
	return bodies, nil
}

// chainMembersFor names the parts: the builder is the chain's own name, and
// the security member exists only when the security phase is on. The builder
// member's actor resolves flag, then the repository entry, then the builder
// default; repo is the chain repository's own settings.
func chainMembersFor(opts ChainOptions, set chain.Settings, repo RepoSettings) []chainMember {
	builder := opts.BuilderActor
	if builder == "" {
		builder = repo.BuilderActor
	}
	members := []chainMember{
		{part: chain.MemberBuilder, name: opts.Name, actor: chainActorOrBuilder(builder), shape: store.ShapeWriter, writer: true},
		{part: chain.MemberReviewer, name: opts.Name + "-rev", actor: set.ReviewerActor, shape: store.ShapeReader},
		{part: chain.MemberPlanner, name: opts.Name + "-plan", actor: set.PlannerActor, shape: store.ShapeReader},
	}
	if set.Security {
		members = append(members, chainMember{part: chain.MemberSecurity, name: opts.Name + "-sec", actor: set.SecurityActor, shape: store.ShapeReader})
	}
	return members
}

// chainActorOrBuilder is the builder member's actor, defaulting to the
// builder actor.
func chainActorOrBuilder(actor string) string {
	if actor == "" {
		return "builder"
	}
	return actor
}

// chainFreeNames refuses a member name that is invalid, already a binding,
// already a chain, or used by an archived chain.
func chainFreeNames(rt Runtime, members []chainMember) error {
	for _, m := range members {
		if err := store.ValidName(m.name); err != nil {
			return err
		}
		if _, err := rt.Store.Load(m.name); err == nil {
			return refusal.New("binding %q already exists: `relevo unbind %s` to start fresh", m.name, m.name)
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if _, err := rt.Store.Chain(m.name); err == nil {
			// A chain row that survives its archived members is the archived
			// reuse, not a live clash: the live binding is already gone here.
			if archived, aerr := rt.Store.HasArchived(m.name); aerr != nil {
				return aerr
			} else if archived {
				return refusal.New("chain name %q was used by an archived chain; pick another name", m.name)
			}
			return refusal.New("chain %q already exists", m.name)
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if archived, err := rt.Store.HasArchived(m.name); err != nil {
			return err
		} else if archived {
			return refusal.New("chain name %q was used by an archived chain; pick another name", m.name)
		}
	}
	return nil
}

// chainResolveActors checks every member's actor has the shape its part needs
// and resolves the candidate that member's round will run, read-only and
// before anything is created. repoActors lists the parts whose actor the
// repository entry supplied, so an unknown actor there is refused naming the
// entry as the source instead of failing on the bare actor; nil leaves the
// old error standing. pins holds at most one map, the start's per-part
// candidate pins; a pinned part resolves with its token exactly as a bind
// with --candidate does, and a part without one takes the policy pick.
// Callers without pins pass none, so the resume-swap shape stays.
func chainResolveActors(rt Runtime, members []chainMember, repoActors map[string]string, pins ...map[string]string) (map[string]resolve.Resolution, error) {
	var pin map[string]string
	if len(pins) > 0 {
		pin = pins[0]
	}
	out := make(map[string]resolve.Resolution, len(members))
	for _, m := range members {
		shape, err := resolve.ActorShape(rt.RoleRegistry(), m.actor)
		if err != nil {
			if entry, ok := repoActors[m.part]; ok && entry == m.actor {
				return nil, chainRepoActorRefusal(m.part, m.actor, err)
			}
			return nil, err
		}
		if shape != m.shape {
			return nil, fmt.Errorf("chain %s actor %q must be a %s actor, not a %s", m.part, m.actor, m.shape, shape)
		}
		res, err := resolve.ResolveRole(rt.RoleRegistry(), rt.Candidates,
			availability.Gates(AvailabilityDeps(rt)), pin[m.part], store.Binding{Role: resolve.NormRole(m.actor)}.WriterRole(), resolve.PickFor(ResolveDeps(rt)))
		if err != nil {
			return nil, err
		}
		out[m.part] = res
	}
	return out, nil
}

// chainRepoActorRefusal is the unknown-actor error for a member actor the
// repository entry supplied: it names the entry as the source, so the human
// fixes the entry instead of the flags. It wraps the registry's own error,
// so the CLI classifies it as the unknown actor it is.
func chainRepoActorRefusal(part, actor string, err error) error {
	return fmt.Errorf("chain %s actor %q comes from the repository entry: %w", part, actor, err)
}

// chainRepoActorsOrRefuse lists the member parts whose actor the repository
// entry supplied to the definition, refusing an entry actor no role of this
// machine defines. The params already carry the repo tier, so it runs before
// the workflow's own validation, which would refuse the bare actor without
// naming the source. It checks the supplied parts in part order, so a start
// naming two unknown entry actors always names the same one first.
func chainRepoActorsOrRefuse(rt Runtime, def workflow.Definition, opts ChainOptions, repo RepoSettings) (map[string]string, error) {
	supplied := chainRepoSuppliedActors(def, opts, repo)
	for _, part := range []string{chain.MemberBuilder, chain.MemberReviewer, chain.MemberPlanner} {
		actor, ok := supplied[part]
		if !ok {
			continue
		}
		if _, err := resolve.ActorShape(rt.RoleRegistry(), actor); err != nil {
			return nil, chainRepoActorRefusal(part, actor, err)
		}
	}
	return supplied, nil
}

// chainBuildMembers builds every member's stored binding: its tier from its
// actor's registry entry, its endpoint from resolveBuilder, and, for the
// writer only, the check, regate budget and scaled round cap the chain
// resolved. plans is the chain's plan count, which sizes the writer's cap.
func chainBuildMembers(ctx context.Context, rt Runtime, members []chainMember, resolutions map[string]resolve.Resolution, base chainBase, set chain.Settings, plans int) ([]store.Binding, error) {
	reg := rt.RoleRegistry()
	built := make([]store.Binding, 0, len(members))
	for _, m := range members {
		res := resolutions[m.part]
		c := res.Candidate
		role := store.Binding{Role: resolve.NormRole(m.actor)}.WriterRole()
		tier := resolve.ResolveTier("", c, reg, role)
		if !m.writer {
			var err error
			if tier, err = resolve.ReaderTier(tier, c.Harness, rt.Policy); err != nil {
				return nil, err
			}
		}
		if err := resolve.CheckTierCap(tier, rt.Policy, false); err != nil {
			return nil, err
		}

		opts := BindOptions{Name: m.name, Candidate: c.Ref().String(), Role: m.actor, CWD: base.worktree, Tier: string(tier)}
		ep, _, err := resolveBuilder(ctx, rt, nil, opts, m.name)
		if err != nil {
			return nil, err
		}
		b := chainMemberBinding(m, ep, c.Ref().String(), base)
		b.BuilderAccount = res.Account
		b.BuilderPinned = res.How == resolve.HowExplicit
		b.Tier = string(tier)
		if m.writer {
			b.Gate = set.Gate
			b.Regate = set.Regate
		}
		b.RoundCap = chainMemberRoundCap(m.part, plans, set)
		built = append(built, b)
	}
	return built, nil
}

// chainMemberBinding is one member's binding: the builder mirrors add's
// literal with its own worktree and branch, the builder role, a writer shape,
// the check and regate budget. A reader shares the builder's tree, carries
// its actor name as its role and its shape, and holds no worktree and no
// gate.
func chainMemberBinding(m chainMember, ep store.Endpoint, token string, base chainBase) store.Binding {
	b := store.Binding{
		Name:             m.name,
		CWD:              base.cwd,
		Subdir:           base.subdir,
		MasterMind:       base.mastermind,
		MasterMindID:     base.mastermindID,
		Builder:          ep,
		BuilderCandidate: token,
		Round:            1,
		State:            store.StateActive,
		Repo:             base.repo,
		RepoRef:          base.repoRef,
		Role:             resolve.NormRole(m.actor),
		Shape:            m.shape,
		Feature:          base.feature,
		Ticket:           base.ticket,
	}
	if m.writer {
		b.Worktree = base.worktree
		b.Branch = base.branch
		b.Base = base.commit
		b.BaseRef = base.baseRef
	}
	return b
}

// chainRow is the chain row a start writes: status running, phase build,
// step building, plan 1, corrections 0, awaiting the builder's first round,
// with the resolved settings and the part names.
func chainRow(opts ChainOptions, set chain.Settings, members []chainMember, base chainBase, planPaths []string, now time.Time) (db.ChainRow, error) {
	paths, err := json.Marshal(planPaths)
	if err != nil {
		return db.ChainRow{}, fmt.Errorf("encode chain paths: %w", err)
	}
	settings, err := json.Marshal(set)
	if err != nil {
		return db.ChainRow{}, fmt.Errorf("encode chain settings: %w", err)
	}
	names := map[string]string{}
	for _, m := range members {
		names[m.part] = m.name
	}
	at := now.UTC()
	return db.ChainRow{
		ID:             db.NewID(),
		Name:           opts.Name,
		Status:         string(chain.StatusRunning),
		Phase:          string(chain.PhaseBuild),
		Step:           string(chain.StepBuilding),
		Plan:           1,
		Plans:          len(planPaths),
		PlanPathsJSON:  paths,
		Corrections:    0,
		SettingsJSON:   settings,
		AwaitingMember: chain.MemberBuilder,
		AwaitingRound:  1,
		Builder:        names[chain.MemberBuilder],
		Reviewer:       names[chain.MemberReviewer],
		Planner:        names[chain.MemberPlanner],
		Security:       names[chain.MemberSecurity],
		Base:           base.commit,
		Branch:         base.branch,
		Repo:           base.repo,
		Worktree:       base.worktree,
		Feature:        opts.Feature,
		Ticket:         base.ticket,
		MasterMindID:   base.mastermindID,
		// Plan 1 starts here: the plan-start commit is the commit the
		// builder's worktree was cut from, so plan 1's review can diff the
		// plan's whole span.
		PlanStartCommit: base.commit,
		CreatedAt:       at,
		UpdatedAt:       at,
	}, nil
}
