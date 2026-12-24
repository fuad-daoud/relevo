package relevo

import (
	"context"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/consult"
	"github.com/fuad-daoud/relevo/internal/store"
)

// payOwedSteps does the first of what a saved close owes b and returns b as it then is:
// the move of its chain, then its reviewer, then its repair round. paid is false when nothing was owed.
// Each step clears its own mark in the save of what it did, so a later tick does the
// next one, and none twice.
func payOwedSteps(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding) (paid bool, next store.Binding, err error) {
	if !owesSteps(b) {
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
	closed := b.Round - 1
	// A round that began since is no longer the one the repair would open, and has changed
	// the tree that the reviewer would read.
	if open || b.OwedRepair != 0 && b.OwedRepair != closed {
		return true, b.WithoutOwedSteps(), nil
	}
	rec, err := chain.RoundGate(tx, b.Name, closed)
	if err != nil {
		return true, b, err
	}
	if b.OwedVerify != "" {
		next, err = payVerify(ctx, rt, tx, b, closed, rec)
		return true, next, err
	}
	next, err = payRepair(ctx, rt, tx, b.Name, closed, b, rec)
	return true, next, err
}

// owesSteps reports whether b's last close owes anything that is to follow it.
func owesSteps(b store.Binding) bool {
	return b.OwedChain != nil || b.OwedRepair != 0 || b.OwedVerify != ""
}

// payVerify starts the reviewer that b's closed round owes. The save of the started one
// is the first that has b without the mark, so a relevo that dies before it leaves the mark.
func payVerify(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, closed int, rec *store.GateRecord) (store.Binding, error) {
	diff, gateLog := b.OwedVerify, ""
	if rec != nil {
		gateLog = rec.LogPath
	}
	b.OwedVerify = ""
	return consult.StartVerify(ctx, consultDeps(rt), tx, b, closed, diff, gateLog)
}

// endOwedSteps forgets what a close of name owed, for a person who ends the binding: it
// is kept when its worktree is, and its next tick would otherwise start a round of it.
func endOwedSteps(rt Runtime, name string) error {
	return rt.Store.WithLock(func(tx *store.Tx) error {
		b, err := tx.Load(name)
		if err != nil || !owesSteps(b) {
			return err
		}
		return tx.Save(b.WithoutOwedSteps())
	})
}
