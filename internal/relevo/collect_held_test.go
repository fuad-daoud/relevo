package relevo

import (
	"context"
	"testing"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// pairWith pairs rt with a machine of that id and name, whose key is new.
func pairWith(t *testing.T, rt Runtime, id, name string) *db.DB {
	t.Helper()
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	pair, err := keys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Tx(func(tx *db.Tx) error {
		return tx.MachinePair(rt.Now(), id, name, keys.MarshalPublic(pair.Public, ""))
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.Private().Tx(func(tx *db.Tx) error { return tx.PeerPut(db.Peer{Machine: id, PairedAt: rt.Now()}) }); err != nil {
		t.Fatal(err)
	}
	return d
}

// hasAll records that a peer said it has everything that is in this machine's list by now.
func hasAll(t *testing.T, d *db.DB, peer string) {
	t.Helper()
	heads, err := changes.Heads(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.PeerSynced(peer, db.PeerSync{}, heads); err != nil {
		t.Fatal(err)
	}
}

// TestARoundStaysOnItsServerUntilEachPairedMachineHasIt pins when the server is told that it
// may delete a round: not before each paired machine said it has it. Until then the round is
// not fetched again and nothing is reported as wrong. A machine whose join did not finish and
// one that was taken out are not waited for.
func TestARoundStaysOnItsServerUntilEachPairedMachineHasIt(t *testing.T) {
	t.Parallel()
	rt, k, _ := keptRound(t)
	d := pairWith(t, rt, "01DESK", "desk")
	pairWith(t, rt, "01TABLET", "tablet")
	if err := d.Private().Tx(func(tx *db.Tx) error { return tx.PeerPut(db.Peer{Machine: "01HALFJOINED"}) }); err != nil {
		t.Fatal(err)
	}
	hasAll(t, d, "01DESK") // of what is there before the round is
	asked := 0
	k.manifestFunc = func(string, int) (remote.Manifest, error) { asked++; return k.manifest, nil }
	pass := func(when string, collected, manifests int) {
		t.Helper()
		n, err := CollectServer(context.Background(), rt, "zen")
		if err != nil || n != collected || len(k.confirmed) != collected || asked != manifests {
			t.Errorf("%s: CollectServer = %d, %v, confirmed %+v after %d manifests, want %d and %d", when, n, err, k.confirmed, asked, collected, manifests)
		}
		problems, err := rt.Store.CollectProblems()
		if err != nil || len(problems) != 0 {
			t.Errorf("%s: the problems are %+v, %v", when, problems, err)
		}
	}
	pass("nobody has it", 0, 1)
	pass("nobody has it still", 0, 1)
	hasAll(t, d, "01DESK")
	pass("the tablet does not have it", 0, 1)
	if err := d.Tx(func(tx *db.Tx) error { return tx.MachineUnpair(rt.Now(), "01TABLET") }); err != nil {
		t.Fatal(err)
	}
	pass("the tablet was taken out", 1, 2)
}

// TestARoundThatGrewIsConfirmedOnceThatIsHeldToo pins that what a paired machine said it has is
// the round as it is here now, and not as it was when a file less was here.
func TestARoundThatGrewIsConfirmedOnceThatIsHeldToo(t *testing.T) {
	t.Parallel()
	rt, k, _ := keptRound(t)
	d := pairWith(t, rt, "01DESK", "desk")
	ctx := context.Background()
	if n, err := CollectServer(ctx, rt, "zen"); err != nil || n != 0 {
		t.Fatalf("CollectServer = %d, %v", n, err)
	}
	hasAll(t, d, "01DESK")
	k.add("001-late.txt", []byte("written after the first pass\n"))
	for range 2 {
		if n, err := CollectServer(ctx, rt, "zen"); err != nil || n != 0 || len(k.confirmed) != 0 {
			t.Errorf("CollectServer = %d, %v, confirmed %+v before the late file is held", n, err, k.confirmed)
		}
	}
	hasAll(t, d, "01DESK")
	if n, err := CollectServer(ctx, rt, "zen"); err != nil || n != 1 {
		t.Errorf("CollectServer = %d, %v, want the round confirmed", n, err)
	}
}
