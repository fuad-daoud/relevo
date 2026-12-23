package relevo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"strconv"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// chainResumePostWriteHook is nil outside tests; a test sets it to fail a
// resume after its first write, reaching the undo path.
var chainResumePostWriteHook func(tx *store.Tx, c db.ChainRow) error

// chainResumeWorkflow continues a halted or stopped chain: it re-enters the
// engine step -- or the one --from names -- applies --param and the old flags
// to the stored definition, gives the chain the machine's current settings,
// creates the members the params brought in, and runs the resumed action.
func chainResumeWorkflow(ctx context.Context, rt Runtime, c db.ChainRow, opts ResumeOptions) (ChainResult, error) {
	rt, plan, err := chainResumePreflight(ctx, rt, c, opts)
	if err != nil {
		return ChainResult{}, err
	}
	out, err := chainResumeCommitWorkflow(ctx, rt, opts, plan)
	if err != nil {
		return ChainResult{}, err
	}
	return chainResumePostGate(ctx, rt, out, opts)
}

// chainResumePlan is everything a resume resolved before it writes.
type chainResumePlan struct {
	def    workflow.Definition
	before workflow.State
	// from is the step to enter, "" for the one the chain is at.
	from string
	set  chain.Settings
	// params are the workflow params this resume gave.
	params map[string]string
	// rounds replace what the chain's rounds ran with.
	rounds remote.ChainRoundSettings
	repins chainResumeRepins
}

// chainResumePreflight runs every refusal and resolution a resume needs before
// writing: the gates, the row's definition and state, the settings, the
// merged params, and the reroute. Nothing is written. The returned runtime runs
// the chain with the settings it will be given.
func chainResumePreflight(ctx context.Context, rt Runtime, c db.ChainRow, opts ResumeOptions) (Runtime, chainResumePlan, error) {
	fail := func(err error) (Runtime, chainResumePlan, error) { return rt, chainResumePlan{}, err }
	if err := resumeRefusal(c); err != nil {
		return fail(err)
	}
	if why := chain.CannotRun(c); why != "" {
		return fail(refusal.New("chain %s cannot be resumed: %s", c.Name, why))
	}
	// A gate change on a server-run writer must reach that server's binding, so
	// it is refused where the server cannot take it. The delivering push waits
	// for every other refusal below to clear.
	if chainResumeChangesGate(opts) {
		if err := resumeRemoteGateRefusal(ctx, rt, c); err != nil {
			return fail(err)
		}
	}
	// A round the halt left open -- no report, no close -- would otherwise be
	// refused for that open round. A resume is the human ending it, so it
	// closes the way a stop does and the resume can open the next one.
	if err := closeDeadMemberRound(ctx, rt, c); err != nil {
		return fail(err)
	}
	// The row's definition and state, migrated onto the engine when the row
	// predates it, so a resume never answers internal on a human-readable row.
	var plan chainResumePlan
	var err error
	if c, plan.def, plan.before, err = chainResumeWorkflowRow(rt, c); err != nil {
		return fail(err)
	}
	if plan.set, err = resumeSettings(rt, c, opts); err != nil {
		return fail(err)
	}
	if plan.def, plan.params, err = chainResumeDefinition(rt, plan.def, opts); err != nil {
		return fail(err)
	}
	if rt, plan, err = chainResumeRounds(rt, c, plan, opts); err != nil {
		return fail(err)
	}
	// A re-pin resolves against the merged definition, so a pin given
	// alongside an actor flag serves the resumed actor. The resolution is
	// read-only; the overlay waits for the commit under the state lock.
	if plan.repins, err = resolveChainResumeRepins(rt, c, plan.def, plan.rounds, opts); err != nil {
		return fail(err)
	}
	// A resume replacing the check on a zero-budget repair-arm halt goes back
	// to that arm's check, so the check runs again under the new command. A
	// plain resume on an arm with no commit since the check goes back too,
	// keeping the arm's spent visits so the re-run cannot buy new rounds. A
	// plain resume on a pass-while-red halt goes back to its gate, keeping
	// every spent visit. The refusal lands here, before the delivery below is
	// superseded and before the lock writes anything.
	var keep resumeKeep
	if plan.from, keep, err = chainResumeReroute(ctx, rt, c, plan.def, plan.before, opts); err != nil {
		return fail(err)
	}
	// A human has looked at the plan: every budget starts fresh, as a resume
	// resets the correction count on the fixed state machine. A no-commit
	// reroute keeps the arm's count, and a red-gate reroute keeps every
	// count, so a repeat red re-halts on the same budget instead of opening
	// a repair round.
	plan.before.Visits = chainResumeVisits(plan.before, keep)
	return rt, plan, nil
}

// chainResumeDefinition is def with the params this resume gave, and those
// params. The old flags fill them exactly as a start's do, so a resume can
// replace the check or the budgets the chain runs under.
func chainResumeDefinition(rt Runtime, def workflow.Definition, opts ResumeOptions) (workflow.Definition, map[string]string, error) {
	params, err := chainResumeFlagParams(def, rt, opts)
	if err != nil {
		return def, nil, err
	}
	maps.Copy(params, opts.Params)
	if len(params) == 0 {
		return def, params, nil
	}
	if def, err = workflow.WithParams(def, params); err != nil {
		return def, nil, refusal.New("%v", err)
	}
	return def, params, nil
}

// chainResumeCommitWorkflow applies the resumed engine step under the state
// lock.
func chainResumeCommitWorkflow(ctx context.Context, rt Runtime, opts ResumeOptions, plan chainResumePlan) (ChainResult, error) {
	var out ChainResult
	err := rt.Store.WithLock(func(tx *store.Tx) error {
		prep, err := chainResumePrepareLocked(ctx, rt, tx, opts, plan)
		if err != nil {
			return err
		}
		if prep, err = chainResumeCommitLocked(ctx, rt, tx, prep, plan, opts); err != nil {
			return err
		}
		out, err = chainResumeApplyActionsLocked(ctx, rt, tx, opts, prep, plan)
		return err
	})
	if err != nil {
		return ChainResult{}, err
	}
	return out, nil
}

// chainResumePostGate answers a still-halted resume and pushes an owed gate
// change: the halt is the answer, so it is refused, not reported as an
// internal fault, and the push waits until the resume committed.
func chainResumePostGate(ctx context.Context, rt Runtime, out ChainResult, opts ResumeOptions) (ChainResult, error) {
	// A resume whose send could not start halts the chain, as the fixed state
	// machine's resume returns the send's own error. The CLI reads a refusal
	// as exit 2 with the reason to act on, and an internal as "send this to
	// bugreport" on a human-readable row.
	if out.Chain.Status == string(workflow.StatusHalted) {
		return out, stillHaltedf("chain %s is still halted: %s", out.Chain.Name, out.Chain.Reason)
	}
	// The resume committed and nothing refused it, so the gate change a placed
	// writer's server is owed can go out now. No later abort of this resume
	// can leave the server ahead of a chain already carrying the new gate.
	if chainResumeChangesGate(opts) {
		if err := resumeRemoteGatePush(ctx, rt, out.Chain, opts); err != nil {
			return ChainResult{}, err
		}
	}
	return out, nil
}

func chainResumeCommitRow(tx *store.Tx, row *db.ChainRow, def workflow.Definition, resumed workflow.State, now time.Time) error {
	defJSON, err := json.Marshal(def)
	if err != nil {
		return fmt.Errorf("encode chain workflow: %w", err)
	}
	row.WorkflowJSON = defJSON
	row.Status = string(resumed.Status)
	stateJSON, err := json.Marshal(resumed)
	if err != nil {
		return fmt.Errorf("encode chain state: %w", err)
	}
	row.StateJSON = stateJSON
	applyChainLegacy(row, def, resumed)
	row.UpdatedAt = now
	return tx.ChainPut(*row)
}

// chainResumePrepared is what the locked resume carries between its phases:
// the row, the resumed engine state with its actions, and the undo facts.
type chainResumePrepared struct {
	row db.ChainRow
	// before is the state the resume found, with the mark it goes on with.
	before    workflow.State
	resumed   workflow.State
	acts      []workflow.Action
	snap      *chainResumeSnapshot
	toConfirm []pendingDelivery
	// manualRound is the newer builder round a resume reviews, 0 when the
	// resume re-runs the halted step instead: the trace names it so a later
	// read tells a reviewed human round from a re-send.
	manualRound int
}

// chainResumePrepareLocked loads the row and resolves the resumed engine
// state, still inside the caller's lock. Nothing that an undo would take back
// is written yet, so its errors return plain.
func chainResumePrepareLocked(ctx context.Context, rt Runtime, tx *store.Tx, opts ResumeOptions, plan chainResumePlan) (chainResumePrepared, error) {
	fail := func(err error) (chainResumePrepared, error) {
		return chainResumePrepared{}, err
	}
	row, err := tx.Chain(opts.Name)
	if err != nil {
		return fail(err)
	}
	if err := resumeRefusal(row); err != nil {
		return fail(err)
	}
	if err := chainResumeUnsettled(ctx, rt, tx, row); err != nil {
		return fail(err)
	}
	snap, err := newChainResumeSnapshot(tx, row)
	if err != nil {
		return fail(err)
	}
	toConfirm, err := collectPendingChainDeliveries(tx, row)
	if err != nil {
		return fail(err)
	}
	if err := setChainSettings(&row, plan.set, plan.rounds); err != nil {
		return fail(err)
	}
	closed, sameRound, err := chainResumeClose(ctx, rt, tx, row, plan.def, plan.before, opts.From, plan.from)
	if err != nil {
		return fail(err)
	}
	resumed, acts, err := workflow.Resume(plan.def, plan.before, workflow.ResumeOpts{From: plan.from, Closed: closed, SameRound: sameRound})
	if err != nil {
		return fail(refusal.New("%v", err))
	}
	manualRound := 0
	if closed != nil && !sameRound {
		manualRound = closed.Round
	}
	before := plan.before
	before.Starting = chainResumeStarting(before, acts, plan.from == "" && manualRound == 0)
	if err := chainResumeRefuseMarked(tx, row, plan.before.Starting, before.Starting); err != nil {
		return fail(err)
	}
	resumed.Closed, resumed.Starting = nil, nil
	return chainResumePrepared{row: row, before: before, resumed: resumed, acts: acts, snap: snap, toConfirm: toConfirm, manualRound: manualRound}, nil
}

// chainResumeClose returns the close a resume feeds, nil for none, and whether it is the
// one the chain awaits already. A round that was sent while the chain was down comes
// first, then the close that the chain was broken off in, then one whose uncommitted work
// has been committed since.
func chainResumeClose(ctx context.Context, rt Runtime, tx *store.Tx, row db.ChainRow, def workflow.Definition, before workflow.State, asked, from string) (closed *workflow.Event, same bool, err error) {
	if closed, err = chainResumeClosed(ctx, rt, tx, row, before); closed != nil || err != nil || asked != "" {
		return closed, false, err
	}
	if from == "" && chainBrokenOff(before) {
		closed, err = chainAwaitedClose(ctx, rt, tx, row, def, before)
		if closed != nil && closed.Kind == workflow.EventStopped {
			closed = nil
		}
		return closed, closed != nil, err
	}
	closed, err = chainResumeDirtyRecovery(ctx, rt, tx, row, before)
	return closed, closed != nil, err
}

// chainResumeStarting is the mark a resume goes on with: that of the start the chain was
// broken off in, where the resume leads to it again. Any other start is marked before
// there is a round or a run, so that no resume, and no chain's own start, is lost between
// its first write and that.
func chainResumeStarting(before workflow.State, acts []workflow.Action, again bool) *workflow.Awaiting {
	act, ok := chainFirstStart(acts)
	if !ok {
		return nil
	}
	if m := before.Starting; again && m != nil && m.Step == act.Step && m.Member == act.Actor {
		return m
	}
	return &workflow.Awaiting{Step: act.Step, Member: act.Actor}
}

// chainResumeCommitLocked writes the resumed row, still inside the caller's
// lock: the added members, what every member runs with, the raised caps, and the
// committed engine state.
// Every error goes through snap.restore.
func chainResumeCommitLocked(ctx context.Context, rt Runtime, tx *store.Tx, prep chainResumePrepared, plan chainResumePlan, opts ResumeOptions) (chainResumePrepared, error) {
	row := prep.row
	plans := len(plan.before.Iter["plans"].Items)
	if len(plan.params) > 0 {
		var err error
		if row, err = chainResumeSyncMembers(ctx, rt, tx, row, plan.def, prep.snap, opts); err != nil {
			return chainResumePrepared{}, prep.snap.restore(tx, err)
		}
	}
	// The re-pin lands after the adds and swaps, so a pin given alongside
	// an actor flag or a phase flag wins over the policy pick the sync
	// stored. It touches re-pinned parts only; the rest keep their stored
	// candidate while the new settings have it.
	if err := chainResumeApplyRepins(ctx, rt, tx, row, plan.repins, plan.set, plans, prep.snap); err != nil {
		return chainResumePrepared{}, prep.snap.restore(tx, err)
	}
	if err := chainResumeRefreshMembers(ctx, rt, tx, row, plan, prep.snap); err != nil {
		return chainResumePrepared{}, prep.snap.restore(tx, err)
	}
	if err := chainResumeRaiseCaps(tx, row, plans, plan.set); err != nil {
		return chainResumePrepared{}, prep.snap.restore(tx, err)
	}
	for _, act := range prep.acts {
		if act.Kind != workflow.ActionSend {
			continue
		}
		if name, merr := chainFlowMemberName(tx, row, act.Actor); merr == nil {
			if _, started, _ := chainStartedRound(tx, name, prep.before, act); started {
				break
			}
			if rerr := resumeOpenRoundRefusal(tx, row, name); rerr != nil {
				return chainResumePrepared{}, prep.snap.restore(tx, rerr)
			}
		}
		break
	}
	// After the last refusal: a refused resume leaves the check to the next one.
	if err := chainResumeEndOtherChecks(ctx, rt, tx, row, prep.acts); err != nil {
		return chainResumePrepared{}, prep.snap.restore(tx, err)
	}
	committed := prep.resumed
	committed.Starting = prep.before.Starting
	if err := chainResumeCommitRow(tx, &row, plan.def, committed, rt.Now().UTC()); err != nil {
		return chainResumePrepared{}, prep.snap.restore(tx, err)
	}
	if chainResumePostWriteHook != nil {
		if err := chainResumePostWriteHook(tx, row); err != nil {
			return chainResumePrepared{}, prep.snap.restore(tx, err)
		}
	}
	prep.row = row
	return prep, nil
}

// chainResumeApplyActionsLocked runs the resume's actions and settles its
// deliveries, still inside the caller's lock. Every error stops what an action
// started and goes through snap.restore.
func chainResumeApplyActionsLocked(ctx context.Context, rt Runtime, tx *store.Tx, opts ResumeOptions, prep chainResumePrepared, plan chainResumePlan) (ChainResult, error) {
	row := prep.row
	resumed := prep.resumed
	gateChanged := chainResumeChangesGate(opts)
	undo := func(err error) error {
		return prep.snap.restore(tx, prep.snap.stopStarted(ctx, rt, tx, err))
	}
	for _, act := range prep.acts {
		if err := chainResumeRunAction(ctx, rt, tx, row, plan.def, prep.before, &resumed, act, gateChanged, prep.manualRound); err != nil {
			return ChainResult{}, undo(err)
		}
	}
	if err := confirmPendingChainDeliveries(tx, prep.toConfirm); err != nil {
		return ChainResult{}, undo(err)
	}
	members, err := chainFlowStoredMembers(tx, row)
	if err != nil {
		return ChainResult{}, undo(err)
	}
	if current, cerr := tx.Chain(opts.Name); cerr == nil {
		row = current
	}
	return ChainResult{Chain: row, Members: members, Plans: len(plan.before.Iter["plans"].Items), ManualRound: prep.manualRound}, nil
}

// chainResumeFlagParams translates a resume's old flags into workflow params,
// the same slots a start's flags fill. A flag the workflow has no slot for is
// refused, so no setting silently takes no effect.
func chainResumeFlagParams(def workflow.Definition, rt Runtime, opts ResumeOptions) (map[string]string, error) {
	out := map[string]string{}
	add := func(flag, param, value string) error {
		if !chain.HasParam(def, param) {
			return refusal.New("%s: workflow %q has no param %q", flag, def.Name, param)
		}
		out[param] = value
		return nil
	}
	if opts.MaxCorrections != nil {
		if err := add("--max-corrections", "max_corrections", strconv.Itoa(*opts.MaxCorrections)); err != nil {
			return nil, err
		}
	}
	if opts.Regate != nil {
		if err := add("--regate", "regate", strconv.Itoa(*opts.Regate)); err != nil {
			return nil, err
		}
	}
	if opts.Security != nil {
		if err := add("--security/--no-security", "scan", strconv.FormatBool(*opts.Security)); err != nil {
			return nil, err
		}
	}
	for _, f := range []struct{ flag, param, value string }{
		{"--reviewer-actor", "reviewer", opts.ReviewerActor},
		{"--planner-actor", "planner", opts.PlannerActor},
		{"--security-actor", "security", opts.SecurityActor},
	} {
		if f.value == "" {
			continue
		}
		if err := add(f.flag, f.param, f.value); err != nil {
			return nil, err
		}
	}
	if opts.Gate != "" || opts.NoGate {
		// The gate flags win over every lower tier, so no repository's
		// settings are read here.
		gate := resolveGateFor(opts.Gate, opts.NoGate, rt.Policy, resolve.RoleChecks(rt.RoleRegistry(), "builder"), RepoSettings{}).Command
		if err := add("--gate/--no-gate", "gate", gate); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// chainResumeClosed builds the step_closed a resume feeds when the awaited run
// step has a newer closed round on its member: a round sent while the chain
// was down, which the engine never saw. It rebuilds the event through the live
// close path, reading the round's stored report entry and its own stream. No
// newer round means no event, and the resume re-runs the step.
//
// A newer round whose report file is not on disk routes nothing either: a
// stop close records the round as stopped without a report, so it is already
// closed as stopped with no body to review. Only a store failure other than
// the missing report is an error.
func chainResumeClosed(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, st workflow.State) (*workflow.Event, error) {
	if st.Awaiting.Member == "" || st.Awaiting.Round <= 0 {
		return nil, nil
	}
	member, err := chainFlowMemberName(tx, c, st.Awaiting.Member)
	if err != nil {
		return nil, err
	}
	newest := chain.NewestClosedRound(tx, member)
	if newest <= st.Awaiting.Round {
		return nil, nil
	}
	// The round the chain was starting is its next step, and not one a human sent.
	if m := st.Starting; m != nil && m.Member == st.Awaiting.Member && m.Round == newest {
		if _, started, err := chainStartedRound(tx, member, st, workflow.Action{Step: m.Step, Actor: m.Member}); err != nil || started {
			return nil, err
		}
	}
	return chainResumeRoundClose(ctx, rt, tx, c, member, newest)
}

// chainResumeRoundClose rebuilds the step_closed of one closed member round
// from its stored report entry; a round with no report on disk gives no event.
func chainResumeRoundClose(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, member string, newest int) (*workflow.Event, error) {
	entry, ok := memberReportEntry(tx, member, newest)
	if !ok {
		return nil, nil
	}
	body, err := rt.Store.ReadFile(entry.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return chainRoundCloseEvent(ctx, rt, tx, c, member, entry, body)
}

// chainRoundCloseEvent is the step_closed of a member's closed round, from its report entry.
func chainRoundCloseEvent(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, member string, entry store.LogEntry, body []byte) (*workflow.Event, error) {
	b, err := tx.Load(member)
	if err != nil {
		return nil, err
	}
	// The close path reads the carried round, so the binding is handed the
	// round that closed rather than the pull-advanced round: a reader's block
	// lives in its stream, and the artifacts belong to the closed round.
	b.Round = entry.Round
	ev, err := chainEventFromCloseWF(ctx, rt, tx, c, b, chainCloseWF{
		Body: body, Path: entry.Path, Outcome: entry.Outcome, Round: entry.Round,
	})
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

func memberReportEntry(tx *store.Tx, name string, round int) (store.LogEntry, bool) {
	entries, err := tx.ReadLog(name)
	if err != nil {
		return store.LogEntry{}, false
	}
	var found store.LogEntry
	ok := false
	for _, e := range entries {
		if e.Direction == store.DirToMasterMind && e.Kind == store.KindReport && e.Round == round {
			found, ok = e, true
		}
	}
	return found, ok
}

// chainResumeRunAction performs one action a resume produced. A send re-running
// the stopped-on round re-hands that round's staged prompt, so the member sees
// the bytes already given; anything else is the engine's ordinary action.
// gateChanged walks a stale repair prompt back to the step's own seed.
func chainResumeRunAction(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, def workflow.Definition, before workflow.State, next *workflow.State, act workflow.Action, gateChanged bool, manualRound int) error {
	if manualRound > 0 {
		// A reviewed human round is named on the trace row, so a later read
		// tells it from a re-send: the send's own reason is otherwise empty.
		act.Reason = fmt.Sprintf("manual r%d", manualRound)
	}
	if act.Kind == workflow.ActionSend {
		if name, text, ok := chainResumeStagedText(rt, tx, c, before, act, gateChanged); ok {
			ev := workflow.Event{Kind: workflow.EventNeedsYou, Step: next.At}
			return chainFlowSendText(ctx, rt, tx, c, def, before, next, ev, act, name, text)
		}
	}
	return chainRunAction(ctx, rt, tx, c, def, before, next, workflow.Event{Kind: workflow.EventNeedsYou, Step: next.At}, act)
}

// chainResumeStagedText returns the staged prompt a resume re-sends: the
// awaited round, when the action re-enters the halted step for the awaited
// member and the staged file is still there. A --from move to another step
// renders that step's seed fresh instead, even for the same actor: the staged
// bytes belong to the halted step. A replaced check walks back past any
// repair prompts, whose bytes name the failed check; a walk ending on a
// non-repair prompt has nothing to re-send.
func chainResumeStagedText(rt Runtime, tx *store.Tx, c db.ChainRow, before workflow.State, act workflow.Action, gateChanged bool) (string, string, bool) {
	if before.Awaiting.Member == "" || before.Awaiting.Round <= 0 || act.Actor != before.Awaiting.Member || act.Step != before.At {
		return "", "", false
	}
	name, err := chainFlowMemberName(tx, c, act.Actor)
	if err != nil {
		return "", "", false
	}
	round := before.Awaiting.Round
	if gateChanged {
		for round > 1 {
			body, berr := rt.Store.ReadFile(rt.Store.PromptPath(name, round))
			if berr != nil || !isRepairPlan(string(body)) {
				break
			}
			round--
		}
	}
	body, err := rt.Store.ReadFile(rt.Store.PromptPath(name, round))
	if err != nil {
		return "", "", false
	}
	// A walk-back off the awaited round onto a non-repair prompt found the
	// build plan or another step's seed; handing it over would run the wrong
	// work, so the engine renders the step's seed fresh instead.
	if round != before.Awaiting.Round && !isRepairPlan(string(body)) {
		return "", "", false
	}
	return name, string(body), true
}

func chainFlowStoredMembers(tx *store.Tx, c db.ChainRow) ([]store.Binding, error) {
	rows, err := chainFlowMembers(tx, c)
	if err != nil {
		return nil, err
	}
	out := make([]store.Binding, 0, len(rows))
	for _, m := range rows {
		b, lerr := tx.Load(m.Binding)
		if lerr != nil {
			return nil, lerr
		}
		out = append(out, b)
	}
	return out, nil
}
