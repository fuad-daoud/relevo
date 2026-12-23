package relevo

import (
	"context"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/store"
)

// payOwedSteps does the first of what a saved close owes b and returns b as it then is:
// the move of its chain, then its repair round. paid is false when nothing was owed.
// Each step clears its own mark in the save of what it did, so a later tick does the
// next one, and none twice.
func payOwedSteps(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding) (paid bool, next store.Binding, err error) {
	if b.OwedChain == nil && b.OwedRepair == 0 {
		return false, b, nil
	}
	entries, err := tx.ReadLog(b.Name)
	if err != nil {
		return true, b, err
	}
	open := store.RoundOpen(entries, b.Round)
	if !open {
		// Before the step, which may open the next round: from then on nothing records
		// the closed one for its owner, and its uncommitted work is not told apart from
		// the next round's.
		b = recordServedClose(ctx, rt, b, entries)
	}
	if b.OwedChain != nil {
		next, err = chainApply(ctx, rt, tx, b, b.OwedChain)
		return true, next, err
	}
	closed := b.OwedRepair
	// A round that began since is no longer the one the repair would open.
	if b.Round != closed+1 || open {
		b.OwedRepair = 0
		return true, b, nil
	}
	rec, err := chain.RoundGate(tx, b.Name, closed)
	if err != nil {
		return true, b, err
	}
	next, err = payRepair(ctx, rt, tx, b.Name, closed, b, rec)
	return true, next, err
}

// endOwedSteps forgets what a close of name owed, for a person who ends the binding: it
// is kept when its worktree is, and its next tick would otherwise start a round of it.
func endOwedSteps(rt Runtime, name string) error {
	return rt.Store.WithLock(func(tx *store.Tx) error {
		b, err := tx.Load(name)
		if err != nil || b.OwedChain == nil && b.OwedRepair == 0 {
			return err
		}
		b.OwedChain, b.OwedRepair = nil, 0
		return tx.Save(b)
	})
}
