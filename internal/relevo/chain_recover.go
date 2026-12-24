package relevo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/housekeep"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// A chain's state names the round or the run it awaits, so it can be saved only once that
// was started. A relevo that dies in between leaves a chain that awaits a close it has had
// already, and no other close will come. So the close and the start are put on the row
// before they happen, and a later relevo feeds the same close again: the transition is a
// pure function, so it leads to the same start, which is then taken as it is found or made
// anew.

// chainKeepClose puts on the chain's row the close that is about to move it on, and
// returns the row. The save of the state that follows takes it away.
func chainKeepClose(tx *store.Tx, c db.ChainRow, ev workflow.Event) (db.ChainRow, error) {
	st, err := chain.WorkflowState(c)
	if err != nil || !st.Takes(ev) {
		return c, err
	}
	return chainPutState(tx, c, chainWithClose(st, ev))
}

func chainWithClose(st workflow.State, ev workflow.Event) workflow.State {
	if ev.Kind == workflow.EventStepClosed || ev.Kind == workflow.EventCheckClosed || ev.Kind == workflow.EventStopped {
		st.Closed = &ev
	}
	return st
}

func chainPutState(tx *store.Tx, c db.ChainRow, st workflow.State) (db.ChainRow, error) {
	body, err := json.Marshal(st)
	if err != nil {
		return c, fmt.Errorf("chain %s state: %w", c.Name, err)
	}
	c.StateJSON = body
	return c, tx.ChainPut(c)
}

// chainBrokenOff reports whether the chain's relevo died while it moved the chain on.
func chainBrokenOff(st workflow.State) bool {
	return st.Closed != nil || st.Starting != nil
}

// chainMarkStart puts on the chain's row what ev is about to have started.
func chainMarkStart(tx *store.Tx, c db.ChainRow, ev workflow.Event, start workflow.Awaiting) error {
	row, err := tx.Chain(c.Name)
	if err != nil {
		return err
	}
	st, err := chain.WorkflowState(row)
	if err != nil {
		return err
	}
	st = chainWithClose(st, ev)
	st.Starting = &start
	_, err = chainPutState(tx, row, st)
	return err
}

// chainStartedRound returns the member's round that st marks as being started for act,
// with the commit it began at, when there is such a round. One that a human has stopped
// since is not the chain's any more, and neither is one a human sent.
func chainStartedRound(tx *store.Tx, name string, st workflow.State, act workflow.Action) (store.Binding, bool, error) {
	m := st.Starting
	if m == nil || m.Member == "" || m.Step != act.Step || m.Member != act.Actor {
		return store.Binding{}, false, nil
	}
	b, err := tx.Load(name)
	if err != nil {
		return b, false, err
	}
	entries, err := tx.ReadLog(name)
	if err != nil {
		return b, false, err
	}
	note := chain.StepNote(tx, name)
	sent := slices.ContainsFunc(entries, func(e store.LogEntry) bool {
		return e.Round == m.Round && e.Direction == store.DirToBuilder && e.Kind == store.KindPrompt && e.Note == note
	})
	if report, closed := memberReportEntry(tx, name, m.Round); !sent || closed && closedByStop(report) {
		return b, false, nil
	}
	if b.Round > m.Round {
		b.Round, b.RoundBaselineHead = m.Round, b.RoundClosedBaselineHead
	}
	return b, true, nil
}

// chainReader is what a store and a transaction on it both read of a chain.
type chainReader interface {
	ChainMembers(name string) ([]db.ChainMemberRow, error)
	Load(name string) (store.Binding, error)
	ReadLog(name string) ([]store.LogEntry, error)
}

// chainMarkedMember returns the member whose round the chain marks as being started, and
// whether that round is open.
func chainMarkedMember(r chainReader, c db.ChainRow) (name string, open bool) {
	st, err := chain.WorkflowState(c)
	if err != nil || st.Starting == nil || st.Starting.Member == "" {
		return "", false
	}
	rows, err := r.ChainMembers(c.Name)
	if err != nil {
		return "", false
	}
	for _, m := range rows {
		if !chain.FlowActorMatch(m.Actor, st.Starting.Member) {
			continue
		}
		b, err := r.Load(m.Binding)
		if err != nil || b.Round != st.Starting.Round {
			return m.Binding, false
		}
		entries, err := r.ReadLog(m.Binding)
		return m.Binding, err == nil && roundOpenIn(entries, b.Round)
	}
	return "", false
}

// closedByStop reports whether a round was ended by a stop, which its entry says first.
func closedByStop(report store.LogEntry) bool {
	note := strings.TrimPrefix(report.Note, "noreport ")
	return note == "stopped" || strings.HasPrefix(note, "stopped ")
}

// chainTakeOrStartRun returns the run that st marks as being started for act, when its
// process was there, and otherwise marks the next one and starts it.
func chainTakeOrStartRun(tx *store.Tx, c db.ChainRow, st workflow.State, ev workflow.Event, act workflow.Action, start func() (int, error)) (int, error) {
	if err := chainFailedStart(tx, c, st, act); err != nil {
		return 0, err
	}
	if run, ok, err := chainStartedRun(tx, c, st, act); ok || err != nil {
		return run, err
	}
	run, _, err := chainNextRun(tx, c.Name, act.Step)
	if err != nil {
		return 0, err
	}
	if err := chainMarkStart(tx, c, ev, workflow.Awaiting{Step: act.Step, Run: run}); err != nil {
		return 0, err
	}
	return start()
}

func chainStartedRun(tx *store.Tx, c db.ChainRow, st workflow.State, act workflow.Action) (int, bool, error) {
	m := st.Starting
	if m == nil || m.Member != "" || m.Step != act.Step {
		return 0, false, nil
	}
	row, err := tx.ChainCheck(c.Name, m.Run)
	if errors.Is(err, store.ErrNotFound) {
		return 0, false, nil
	}
	switch row.Result {
	case chainCheckStarting, chainCheckCouldNotStart, chainCheckStopped:
		return 0, false, err
	}
	return m.Run, err == nil && row.Step == act.Step && !chainStartFailed(row), err
}

// chainStartFailed reports whether a run was refused a process, which its row tells by the
// error it has without one.
func chainStartFailed(row db.ChainCheckRow) bool {
	return row.Result == "error" && row.PID == 0
}

// chainFailedStart returns the failure of the start that st marks for act, when that is on
// record: it is what the start would have returned, had its relevo not died. Taken for a
// run, it would be a red check and buy a repair.
func chainFailedStart(tx *store.Tx, c db.ChainRow, st workflow.State, act workflow.Action) error {
	if st.Starting == nil || st.Starting.Step != act.Step {
		return nil
	}
	row, err := tx.ChainCheck(c.Name, st.Starting.Run)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil || !chainStartFailed(row) {
		return err
	}
	def, err := chain.WorkflowDef(c)
	if err != nil {
		return err
	}
	if isCleanupStep(def, act.Step) {
		return startFailure(c, "cleanup", row)
	}
	return startFailure(c, "check", row)
}

// chainFlowStartRun is chainTakeOrStartRun for a step of the workflow, which also takes a
// run that is in flight without a mark.
func chainFlowStartRun(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, def workflow.Definition, st workflow.State, ev workflow.Event, act workflow.Action) (int, error) {
	return chainTakeOrStartRun(tx, c, st, ev, act, func() (int, error) {
		if isCleanupStep(def, act.Step) {
			return chainStartOrAdoptCleanup(ctx, rt, tx, c, act.Step, act.Command)
		}
		return chainStartOrAdoptCheck(ctx, rt, tx, c, act.Step, act.Command)
	})
}

// chainRecover makes the transition that a running chain was broken off in. It does
// nothing for one whose awaited round or run is still open. It makes only one, as the
// next tick goes on from there.
func chainRecover(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow) error {
	if len(c.WorkflowJSON) == 0 || len(c.StateJSON) == 0 {
		return nil
	}
	def, err := chain.WorkflowDef(c)
	if err != nil {
		return err
	}
	st, err := chain.WorkflowState(c)
	if err != nil {
		return err
	}
	ev, err := chainAwaitedClose(ctx, rt, tx, c, def, st)
	switch {
	case err != nil:
		return err
	case ev != nil && ev.Run > 0 && !isCleanupStep(def, ev.Step):
		if halted, err := housekeep.ChainHaltOnEnvironment(ctx, HousekeepDeps(rt), tx, c, ev.Run, *ev); halted || err != nil {
			return err
		}
		return chainAdvance(ctx, rt, tx, c, *ev)
	case ev != nil:
		return chainAdvance(ctx, rt, tx, c, *ev)
	case st.Awaiting.Member != "" && st.Awaiting.Round > 0:
		return chainPayOwedClose(ctx, rt, tx, c, st.Awaiting)
	case st.Awaiting.Member == "" && st.Awaiting.Run > 0:
		return chainHoldAgain(ctx, rt, tx, c, def, st.Awaiting.Run)
	case st.Starting == nil || st.Awaiting.Round > 0 || st.Starting.Step != st.Awaiting.Step:
		return nil
	}
	return chainStartAgain(ctx, rt, tx, c, def, st)
}

// chainPayOwedClose moves the chain on by the close of the round it awaits, when that
// close was saved and its relevo died before the chain had a part in it: the member's
// binding still holds it. The sweep does it before it looks at the members, as the close
// itself would have.
func chainPayOwedClose(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, awaited workflow.Awaiting) error {
	rows, err := chainFlowMembers(tx, c)
	if err != nil {
		return err
	}
	// A member that is not on the list any more, or whose binding is gone, is the
	// sweep's to halt the chain for.
	i := slices.IndexFunc(rows, func(m db.ChainMemberRow) bool { return chain.FlowActorMatch(m.Actor, awaited.Member) })
	if i < 0 {
		return nil
	}
	b, err := tx.Load(rows[i].Binding)
	if memberGone(err) {
		return nil
	}
	if err != nil || b.OwedChain == nil || b.OwedChain.Round != awaited.Round {
		return err
	}
	// Before the chain moves, as that may open the member's next round, and the closed one
	// is not recorded for its owner any more once it has.
	if err := chainServeClosed(ctx, rt, tx, b, awaited.Round); err != nil {
		return err
	}
	if b, err = tx.Load(b.Name); err != nil {
		return err
	}
	next, err := chainApply(ctx, rt, tx, b, b.OwedChain)
	if err != nil {
		return err
	}
	return tx.Save(next)
}

// chainHoldAgain goes on with a run that ended without a verdict, when its relevo died in
// the start of the run that takes its place, or that start failed.
func chainHoldAgain(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, def workflow.Definition, run int) error {
	row, err := tx.ChainCheck(c.Name, run)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil || (row.Result != "timeout" && row.Result != chainCheckCouldNotStart) {
		return err
	}
	if _, _, err = chainHoldCheck(ctx, rt, tx, c, row); err == nil {
		return nil
	}
	if isCleanupStep(def, row.Step) {
		return chainAdvance(ctx, rt, tx, c, chainCleanupFailed(row, err))
	}
	if retry := (*chainRetryError)(nil); errors.As(err, &retry) {
		_, err = chainHaltForStart(ctx, rt, tx, c, run, retry)
		return err
	}
	return chainTickAdvanceFailure(ctx, rt, tx, c, run, err)
}

// chainStartAgain makes the start that the chain itself, or a resume, was broken off in.
// The member gets the bytes that were staged for it: a resume may have sent others than
// the step's seed.
func chainStartAgain(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, def workflow.Definition, st workflow.State) error {
	act, ok := workflow.AwaitedAction(def, st)
	if !ok {
		return nil
	}
	next := cloneFlowState(st)
	next.Closed, next.Starting = nil, nil
	var ev workflow.Event
	// The first start of a chain has no row in its trace, and a resume has one.
	if events, err := tx.ChainEvents(c.Name); err != nil {
		return err
	} else if len(events) > 0 {
		ev = workflow.Event{Kind: workflow.EventNeedsYou, Step: st.Awaiting.Step}
	}
	if act.Kind == workflow.ActionSend && st.Starting.Round > 0 {
		name, err := chainFlowMemberName(tx, c, act.Actor)
		if err != nil {
			return err
		}
		if staged, err := rt.Store.ReadFile(rt.Store.PromptPath(name, st.Starting.Round)); err == nil {
			return chainFlowSendText(ctx, rt, tx, c, def, st, &next, ev, act, name, string(staged))
		}
	}
	return chainRunAction(ctx, rt, tx, c, def, st, &next, ev, act)
}

// chainStartFailedOnceSaved has a chain wait for a human when its first start failed after it
// was saved, and returns cause with what becomes of the chain. The mark of a round or a run
// that is there all the same is left to the next tick, which takes it, and so is one of a
// chain that could not be halted.
func chainStartFailedOnceSaved(ctx context.Context, rt Runtime, tx *store.Tx, name string, cause error) error {
	halted, err := chainHaltUnstarted(ctx, rt, tx, name, cause)
	if err != nil {
		slog.Error("chain whose start failed not halted", "chain", name, "err", err)
	}
	if halted {
		return fmt.Errorf("chain %s is saved, but could not start: %w; `relevo chain --resume --name %s` starts it once the cause is fixed", name, cause, name)
	}
	return fmt.Errorf("chain %s is saved, and the daemon goes on with its start, which failed here: %w", name, cause)
}

func chainHaltUnstarted(ctx context.Context, rt Runtime, tx *store.Tx, name string, cause error) (bool, error) {
	c, err := tx.Chain(name)
	if err != nil {
		return false, err
	}
	st, err := chain.WorkflowState(c)
	if err != nil || st.Starting == nil || c.Status != string(chain.StatusRunning) {
		return c.Status == string(chain.StatusHalted), err
	}
	if open, err := chainMarkedOpen(tx, c, st); open || err != nil {
		return false, err
	}
	err = chainSweepFlowHalt(ctx, rt, tx, c, fmt.Sprintf("could not start: %v", cause))
	return err == nil, err
}

// chainAwaitedClose returns the close of the round or the run that the chain awaits, as it
// was fed before its relevo died, and nil while there is none.
func chainAwaitedClose(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, def workflow.Definition, st workflow.State) (*workflow.Event, error) {
	ev := st.Closed
	if ev != nil && ev.Member != "" {
		return chainKeptRoundClose(ctx, rt, tx, c, ev)
	}
	if ev != nil || st.Awaiting.Member != "" || st.Awaiting.Run == 0 {
		return ev, nil
	}
	// The run's own row tells of a check that closed before anything was put on the chain's.
	row, err := tx.ChainCheck(c.Name, st.Awaiting.Run)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ev = &workflow.Event{Kind: workflow.EventCheckClosed, Step: st.Awaiting.Step, Run: row.Run, Log: row.Log}
	switch row.Result {
	case chainCheckStopped:
		return &workflow.Event{Kind: workflow.EventStopped, Step: ev.Step, Run: row.Run}, nil
	case "pass", "fail", "error":
	default:
		return nil, nil
	}
	if isCleanupStep(def, ev.Step) {
		ev.Result, ev.ExitCode, ev.DurationMS = "done", row.ExitCode, row.DurationMS
		return ev, nil
	}
	ev.Result = chainCheckResult(row.Result)
	ev.RepeatRed = chainRepeatRedCheck(rt, c, st, ev.Step, row.Log)
	return ev, nil
}

// chainKeptRoundClose returns the close of a member's round, which is on the chain's row,
// once the binding has left the round: until then the round is still to close.
func chainKeptRoundClose(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, ev *workflow.Event) (*workflow.Event, error) {
	name, err := chainFlowMemberName(tx, c, ev.Member)
	if err != nil {
		return nil, err
	}
	b, err := tx.Load(name)
	if memberGone(err) {
		return nil, nil
	}
	if err != nil || b.Round <= ev.Round {
		return nil, err
	}
	return ev, chainServeClosed(ctx, rt, tx, b, ev.Round)
}

// chainServeClosed records a served round's end for its owner, which the close does after
// it has moved the chain.
func chainServeClosed(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, round int) error {
	if b.Serve == nil || b.Serve.ClosedRound >= round || b.Round != round+1 || rt.CloseServedRound == nil {
		return nil
	}
	return tx.Save(rt.CloseServedRound(ctx, rt.forRound(b), b))
}

// chainTakeMarked has a running chain await the round or the run it was starting when its
// relevo died, while that is still open, and returns the chain's row as it then is. A stop
// calls it: without it the stop would end what closed before, and leave the marked process
// running. One that has ended is left as it is, and the resume feeds its close on: taking
// it here would start the step after it, only for the stop to end that at once.
func chainTakeMarked(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow) (db.ChainRow, error) {
	if len(c.StateJSON) == 0 || c.Status != string(chain.StatusRunning) {
		return c, nil
	}
	st, err := chain.WorkflowState(c)
	if err != nil || st.Starting == nil {
		return c, err
	}
	open, err := chainMarkedOpen(tx, c, st)
	if err != nil || !open {
		return c, err
	}
	if err := chainRecover(ctx, rt, tx, c); err != nil {
		return c, err
	}
	return tx.Chain(c.Name)
}

// chainMarkedOpen reports whether the round or the run that st marks as being started is
// the chain's, and still open.
func chainMarkedOpen(tx *store.Tx, c db.ChainRow, st workflow.State) (bool, error) {
	act := workflow.Action{Step: st.Starting.Step, Actor: st.Starting.Member}
	if act.Actor == "" {
		run, started, err := chainStartedRun(tx, c, st, act)
		if err != nil || !started {
			return false, err
		}
		row, err := tx.ChainCheck(c.Name, run)
		return err == nil && !chainCheckSettled(row), err
	}
	name, err := chainFlowMemberName(tx, c, act.Actor)
	if err != nil {
		return false, err
	}
	if _, started, err := chainStartedRound(tx, name, st, act); err != nil || !started {
		return false, err
	}
	_, open := chainMarkedMember(tx, c)
	return open, nil
}
