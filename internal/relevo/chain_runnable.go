package relevo

import (
	"context"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// chainHaltStranded halts a chain waiting on a step of no kind this release
// knows: nothing else ever answers such a step, so the chain would read as
// running for good. It reports whether the chain is ended.
//
// The caller listed c before it took the lock, so the row is read again: a
// person may have stopped the chain since, and halting from the old row would
// undo that and deliver a second end.
func chainHaltStranded(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, def workflow.Definition, st workflow.State) (bool, error) {
	if len(def.Steps[st.Awaiting.Step].Kinds()) > 0 {
		return false, nil
	}
	cur, err := tx.Chain(c.Name)
	if err != nil {
		return false, err
	}
	if chainFlowTerminal(workflow.Status(cur.Status)) {
		return true, nil
	}
	why := chain.CannotRun(cur)
	if why == "" {
		return false, nil
	}
	return true, chainSweepFlowHalt(ctx, rt, tx, cur, why)
}
