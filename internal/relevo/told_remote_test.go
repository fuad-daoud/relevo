package relevo

import (
	"context"
	"slices"
	"testing"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// TestTheEndOfAServersChainIsToldOnce: all that a pull brings of a chain that ended is in
// one entry of it, its whole trace included, and every round of it was told of before.
func TestTheEndOfAServersChainIsToldOnce(t *testing.T) {
	t.Parallel()
	fr := chainPullFake(chainPullTraceView(traceStep(1, "building", "shop", 1)))
	w := toldWorldOf(t, chainPullRuntime(t, fr))
	seedServerChain(t, w.rt, "shop")
	w.want(t, "the start", "project", "binding shop active", "binding shop-rev active", "binding shop-plan active", "chain shop running")
	pullRounds(t, w.rt, "shop")
	w.ticks(t, 2)
	w.want(t, "the first round", "round shop 1 started", "round shop 1 finished")

	fr.getChainResp = chainPullTraceView(traceStep(1, "building", "shop", 1), traceStep(2, "reviewing", "shop-rev", 1), traceStep(3, "shipping", "shop", 1))
	fr.getChainResp.Status = string(chain.StatusDone)
	pullRounds(t, w.rt, "shop")
	w.ticks(t, 2)
	w.want(t, "the end", "chain shop done", "round shop 1 later")
	if got := chainTrace(t, w.rt, "shop"); len(got) != 3 {
		t.Errorf("the copy has %d steps, want 3", len(got))
	}
	pullRounds(t, w.rt, "shop")
	w.ticks(t, 2)
	w.want(t, "a pull of the same")
}

// TestARoundFromAServerIsToldOnceWithAllTheServerSays: the switches and the stop that a
// server names are part of the round's close, so the entry of its end has them and none
// comes after.
func TestARoundFromAServerIsToldOnceWithAllTheServerSays(t *testing.T) {
	t.Parallel()
	w := newToldWorld(t)
	w.bindAndSend(t, "")
	b := remoteClosedBinding(t, w.rt)
	writeRoundReport(t, w.rt, b, 1)
	if err := w.rt.Store.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	w.want(t, "a send", "binding webshop active", "round webshop 1 started")
	view := remote.BindingView{ClosedRound: 1, Switches: []string{"switched builder (a)", "switched builder (b)"}, Stopped: "killed"}
	if err := w.rt.Store.WithLock(func(tx *store.Tx) error {
		cur, err := tx.Load(b.Name)
		if err != nil {
			return err
		}
		next, err := applyCatchUpReport(context.Background(), w.rt, tx, cur, &closedRound{View: view})
		if err != nil {
			return err
		}
		return tx.Save(next)
	}); err != nil {
		t.Fatalf("applyCatchUpReport: %v", err)
	}
	w.ticks(t, 5)
	w.want(t, "the end of the round", "round webshop 1 finished")
	want := []string{"switched builder (a)", "switched builder (b)", "stopped/killed"}
	if got := w.lastNotes(t, store.KindSwitch, store.KindStop); !slices.Equal(got, want) {
		t.Errorf("the entry tells of %q, want %q", got, want)
	}
}
