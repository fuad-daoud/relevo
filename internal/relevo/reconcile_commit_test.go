package relevo

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// tickCommit runs one daemon tick over b and returns the binding as it stands
// on disk afterwards: Reconcile persists nothing, so a test about what a tick
// commits drives this instead.
func tickCommit(t *testing.T, rt Runtime, b store.Binding) store.Binding {
	t.Helper()
	if err := NewDaemon(rt, time.Second).tickOne(context.Background(), b, 0); err != nil {
		t.Fatalf("tickOne: %v", err)
	}
	got, err := rt.Store.Load(b.Name)
	if err != nil {
		t.Fatalf("Load after tick: %v", err)
	}
	return got
}

// TestReconcile_ARefusedSaveLeavesTheRecordAndTheRetryStampsIt pins that a
// reconcile whose commit was refused leaves the stored state untouched, and
// that the retry commits the same transition.
//
// The provocation is the binding's own directory: replacing it with a regular
// file makes the save at the end of the tick refuse ("create binding dir: ...
// is not a directory"), while the reconcile above it still runs and still
// proposes its transition. The stale stamp is that transition -- the one change
// this tick proposes.
func TestReconcile_ARefusedSaveLeavesTheRecordAndTheRetryStampsIt(t *testing.T) {
	t.Parallel()

	rt, b := sentBinding(t)

	haltedAt := baseTime.Add(-5 * time.Hour)
	b.State = store.StateNeedsYou
	b.Halt = "builder blocked at a dialog"
	b.HaltAt = haltedAt
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}

	dir := rt.Store.Dir(b.Name)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("remove binding dir: %v", err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("plant file at the binding dir: %v", err)
	}

	d := NewDaemon(rt, time.Second)
	if err := d.tickOne(context.Background(), b, 0); err == nil {
		t.Fatal("tickOne = nil, want the save refused")
	} else if !strings.Contains(err.Error(), "is not a directory") {
		t.Fatalf("tickOne error = %v, want the refusal to come from the save", err)
	}

	stored, err := rt.Store.Load(b.Name)
	if err != nil {
		t.Fatalf("Load after the refused tick: %v", err)
	}
	if !stored.StaleSince.IsZero() {
		t.Errorf("StaleSince = %s on disk, want it unstamped: the save did not commit", stored.StaleSince)
	}

	// The retry commits the same transition.
	if err := os.Remove(dir); err != nil {
		t.Fatalf("remove the planted file: %v", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("restore binding dir: %v", err)
	}
	got := tickCommit(t, rt, stored)
	if !got.StaleSince.Equal(haltedAt) {
		t.Fatalf("StaleSince = %s after the retry, want the halt time %s", got.StaleSince, haltedAt)
	}
}

// TestAStallIsStampedOncePerEpisode pins the committed stall clock: the first
// stalled tick stamps it, later ticks keep that stamp, and a moving stream
// clears it.
func TestAStallIsStampedOncePerEpisode(t *testing.T) {
	t.Parallel()

	fr := newFakeRunner()
	rt, b := sentHeadless(t, fr)

	now := baseTime.Add(10 * time.Minute)
	rt = at(rt, 10*time.Minute)
	b.RoundStartedAt = now.Add(-30 * time.Minute)
	stream := rt.Store.RunnerStreamPath(b.Name, b.Round)
	if err := os.WriteFile(stream, []byte("line\n"), 0o644); err != nil {
		t.Fatalf("write stream: %v", err)
	}
	quietAt := now.Add(-20 * time.Minute)
	if err := os.Chtimes(stream, quietAt, quietAt); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	// The stalled round is store state, not an in-memory patch: the tick reads
	// the binding back from disk, as the daemon does.
	if err := rt.Store.Save(b); err != nil {
		t.Fatalf("save stalled binding: %v", err)
	}

	got := tickCommit(t, rt, b)
	first := got.StalledSince
	if first.IsZero() {
		t.Fatal("StalledSince is zero after a stalled tick, want it stamped")
	}
	// A tick samples at most once per progress interval, so each one below runs
	// a minute after the last.
	for _, after := range []time.Duration{11 * time.Minute, 12 * time.Minute} {
		got = tickCommit(t, at(rt, after), got)
		if !got.StalledSince.Equal(first) {
			t.Fatalf("StalledSince = %s on a later stalled tick, want the episode's first stamp %s", got.StalledSince, first)
		}
	}

	// The stream moves: the stall clears.
	if err := os.Chtimes(stream, now, now); err != nil {
		t.Fatalf("chtimes back: %v", err)
	}
	if got = tickCommit(t, at(rt, 13*time.Minute), got); !got.StalledSince.IsZero() {
		t.Fatalf("StalledSince = %s after the stream moved, want it cleared", got.StalledSince)
	}
}

// TestOneTickInstallsARemoteCloseAndAdvances pins that the tick which sees a server's
// closed round installs its files and saves the binding at the next round.
func TestOneTickInstallsARemoteCloseAndAdvances(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := storetest.New(t)
	if err := st.Save(remoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	rt := Runtime{
		Store: st, Remote: roundClosedRemote(), Transport: &fakeTransport{},
		Now: func() time.Time { return baseTime },
	}

	if err := NewDaemon(rt, time.Second).Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	got, err := st.Load("api")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Round != 2 {
		t.Fatalf("Round = %d, want the settled round 2", got.Round)
	}
	if body, err := st.ReadFile(st.ReportPath("api", 1)); err != nil || string(body) != "Finished round 1\n" {
		t.Errorf("the report of round 1 = %q, %v, want it installed", body, err)
	}
}
