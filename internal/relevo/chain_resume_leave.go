package relevo

import (
	"context"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// chainFirstStart is the first action of acts that starts a round or a run.
func chainFirstStart(acts []workflow.Action) (workflow.Action, bool) {
	for _, act := range acts {
		if act.Kind == workflow.ActionSend || act.Kind == workflow.ActionRunCheck {
			return act, true
		}
	}
	return workflow.Action{}, false
}

// chainResumeRefuseMarked refuses a resume that goes on with another start than the
// round the chain marks, while that round is open: a resume to another step, or to a
// round a human sent. The marked process would run on beside the step the resume
// starts, so the human ends it first, as for any open round.
func chainResumeRefuseMarked(tx *store.Tx, c db.ChainRow, was, now *workflow.Awaiting) error {
	if was == nil || now != nil && *now == *was {
		return nil
	}
	name, open := chainMarkedMember(tx, c)
	if !open {
		return nil
	}
	return &RoundOpenError{Member: name, Round: was.Round}
}

// chainResumeEndOtherChecks ends a check that runs for no step the resume goes on with:
// no close of it is awaited any more, and a later check would take it for its own. A
// check of the step the resume enters is taken as it is.
func chainResumeEndOtherChecks(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, acts []workflow.Action) error {
	run, err := chainCheckLiveRun(ctx, rt, tx, c)
	if err != nil || run == 0 {
		return err
	}
	row, err := tx.ChainCheck(c.Name, run)
	if err != nil {
		return err
	}
	if act, ok := chainFirstStart(acts); ok && act.Kind == workflow.ActionRunCheck && act.Step == row.Step {
		return nil
	}
	return chainKillRunningChecks(ctx, rt, tx, c)
}
