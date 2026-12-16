package relevo

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/store"
)

// The tests here drive a chain pull twice over an unchanged server view. The
// property they pin is the round's cost: a pull that changes nothing writes
// nothing -- no binding, chain or session row -- and a
// pull that does change something still writes exactly what it did before.

// writesPerTable counts the rows written to each table since w began.
func writesPerTable(t *testing.T, w *dbtest.Writes) map[string]int {
	t.Helper()
	out := map[string]int{}
	// Asked for by name once, so that a table that was renamed fails here.
	_ = w.Rows(t, "binding", "round", "event", "round_file", "chain", "session")
	for _, change := range w.Rows(t) {
		_, table, _ := strings.Cut(change, " ")
		out[table]++
	}
	return out
}

// chainPullRoundFilesFail serves every member through base except one, whose
// round files can never be fetched: the fetch at the loop's head breaks the
// member's install there and its mirror round never advances.
func chainPullRoundFilesFail(fail string, base func(context.Context, string, string, int, string) (io.ReadCloser, error)) func(context.Context, string, string, int, string) (io.ReadCloser, error) {
	return func(ctx context.Context, server, name string, round int, kind string) (io.ReadCloser, error) {
		if name == fail {
			return nil, errors.New("the round files for " + fail + " cannot be fetched")
		}
		return base(ctx, server, name, round, kind)
	}
}

// TestChainPullStoppedViewSettlesBehindMembers pins a server-stopped chain one
// member of which can never catch up: the mirror settles to stopped with the
// one end delivery, and a repeated pass over the same view writes nothing --
// no binding, chain or session row, and no updated_at
// column moves.
//
// The member that can never catch up is the builder: it sits at the seeded
// round 1 while the server closed round 1, and its round-file fetch fails
// deterministically, so the strict caught-up guard would hold the mirror open
// forever. The reviewer is caught up and installs its round.
func TestChainPullStoppedViewSettlesBehindMembers(t *testing.T) {
	t.Parallel()

	fr := chainPullFake(chainPullView("shop", string(chain.StatusStopped), 1, 1, 0))
	fr.roundFileFunc = chainPullRoundFilesFail("shop", chainPullFiles())
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")
	writes := dbtest.CountWrites(t, rt.Store.StoresDir())

	pullRounds(t, rt, "shop")

	if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusStopped) {
		t.Errorf("mirror status = %q, want stopped: a server-stopped chain settles even with a member behind", row.Status)
	}
	if pending := chainPendingChain(t, rt, "shop"); len(pending) != 1 {
		t.Fatalf("pending deliveries = %d, want the one end delivery", len(pending))
	}
	if got := chainBinding(t, rt, "shop"); got.Round != 1 {
		t.Fatalf("builder round = %d, want 1: its closed round cannot be fetched", got.Round)
	}
	if got := chainBinding(t, rt, "shop-rev"); got.Round != 2 {
		t.Errorf("reviewer round = %d, want 2: its closed round keeps installing", got.Round)
	}

	row := chainStoredRow(t, rt, "shop")
	rev := chainBinding(t, rt, "shop-rev")
	before := writesPerTable(t, writes)
	pullRounds(t, rt, "shop")
	after := writesPerTable(t, writes)

	for _, tbl := range []string{"binding", "round", "event", "round_file", "chain", "session"} {
		if after[tbl] != before[tbl] {
			t.Errorf("rows written to %s = %d after, %d before: a repeated pull of an unchanged view writes nothing", tbl, after[tbl], before[tbl])
		}
	}
	if row2 := chainStoredRow(t, rt, "shop"); !row2.UpdatedAt.Equal(row.UpdatedAt) {
		t.Errorf("chain row updated_at = %v, want it stable at %v: an unchanged row keeps its stamp", row2.UpdatedAt, row.UpdatedAt)
	}
	if rev2 := chainBinding(t, rt, "shop-rev"); !rev2.UpdatedAt.Equal(rev.UpdatedAt) {
		t.Errorf("reviewer updated_at = %v, want it stable at %v: an unchanged member keeps its stamp", rev2.UpdatedAt, rev.UpdatedAt)
	}
	if !chain.StatusTerminal(chainStoredRow(t, rt, "shop").Status) {
		t.Errorf("mirror status after a second pass = %q, want still stopped", chainStoredRow(t, rt, "shop").Status)
	}
}

// TestChainPullSaveIfChangedDropsNothingButTheStamp pins the comparison the
// pull's saves run under: a record equal to the stored one but for the stamp
// saves nothing, and a moved field saves. The stamp observation is the
// row written, because Save restamps on every call. The field case includes a
// poll cache the pass nulls out of a record that holds it: the empty pointer
// costs exactly one save (the null-out the pass performs is a real change),
// and the record the write leaves behind -- nulls, as the pass recomputes
// them -- is untouched by every pass after it, which is what the no-op
// two-pass tests rest on.
func TestChainPullSaveIfChangedDropsNothingButTheStamp(t *testing.T) {
	t.Parallel()

	rt, _ := chainRuntime(t)
	repo := rt.Store.Dir("webshop")
	b := store.Binding{
		Name: "webshop", CWD: repo, Round: 1, State: store.StateActive,
		Builder: store.Endpoint{Mode: store.ModeHeadless},
	}
	if err := rt.Store.Save(b); err != nil {
		t.Fatalf("seed: %v", err)
	}
	writes := dbtest.CountWrites(t, rt.Store.StoresDir())
	count := func() int {
		return writesPerTable(t, writes)["binding"]
	}

	// Equal but for the stamp: nothing is written.
	before := count()
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		cur, err := tx.Load("webshop")
		if err != nil {
			return err
		}
		return chainPullSaveIfChanged(tx, cur, cur)
	}); err != nil {
		t.Fatalf("pass an unchanged record: %v", err)
	}
	if count() != before {
		t.Errorf("binding rows written = %d, want %d: an unchanged record saves nothing", count(), before)
	}

	// A moved field saves exactly once.
	before = count()
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		cur, err := tx.Load("webshop")
		if err != nil {
			return err
		}
		snap := cur
		cur.Round = 2
		return chainPullSaveIfChanged(tx, snap, cur)
	}); err != nil {
		t.Fatalf("pass a round advance: %v", err)
	}
	if count() != before+1 {
		t.Errorf("binding rows written = %d, want %d: a moved field saves once", count(), before+1)
	}
	if cur := chainBinding(t, rt, "webshop"); cur.Round != 2 {
		t.Errorf("round = %d, want 2: the moved field persisted", cur.Round)
	}

	// A poll cache that passes off the record saves once -- the null-out is
	// a real change -- and the record the save leaves holds the cache nil,
	// which the next pass over the same view must read as unchanged.
	b2 := chainBinding(t, rt, "webshop")
	b2.Builder.RemoteQueue = &store.QueueFacts{Position: 1}
	if err := rt.Store.Save(b2); err != nil {
		t.Fatalf("seed a held poll cache: %v", err)
	}
	before = count()
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		cur, err := tx.Load("webshop")
		if err != nil {
			return err
		}
		snap := cur
		cur.Builder.RemoteQueue = nil
		cur.Builder.RemoteLive = nil
		return chainPullSaveIfChanged(tx, snap, cur)
	}); err != nil {
		t.Fatalf("null the poll cache out: %v", err)
	}
	if count() != before+1 {
		t.Errorf("binding rows written = %d, want %d: nulling a held poll cache saves once", count(), before+1)
	}
	before = count()
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		cur, err := tx.Load("webshop")
		if err != nil {
			return err
		}
		cur.Builder.RemoteQueue = nil
		cur.Builder.RemoteLive = nil
		return chainPullSaveIfChanged(tx, cur, cur)
	}); err != nil {
		t.Fatalf("pass the settled record again: %v", err)
	}
	if count() != before {
		t.Errorf("binding rows written = %d, want %d: a settled null cache saves nothing", count(), before)
	}

	// A pass that moves only machine-local fields is what every running member
	// sees: the local copy changes, the shared row and its stamp do not.
	b3 := chainBinding(t, rt, "webshop")
	b3.Builder.RemoteLive = &store.LiveFacts{PID: 4711}
	if err := rt.Store.Save(b3); err != nil {
		t.Fatalf("seed a live view: %v", err)
	}
	stamp := chainBinding(t, rt, "webshop").UpdatedAt
	before = count()
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		cur, err := tx.Load("webshop")
		if err != nil {
			return err
		}
		snap := cur
		cur.Builder.RemoteLive = nil
		cur.Builder.RemoteStatus = "running"
		return chainPullSaveIfChanged(tx, snap, cur)
	}); err != nil {
		t.Fatalf("pass a live-only move: %v", err)
	}
	if count() != before {
		t.Errorf("binding rows written = %d, want %d: a live-only pass rewrote the shared row", count(), before)
	}
	got := chainBinding(t, rt, "webshop")
	if !got.UpdatedAt.Equal(stamp) {
		t.Errorf("updated_at = %v, want %v: a live-only pass moved the stamp", got.UpdatedAt, stamp)
	}
	if got.Builder.RemoteLive != nil || got.Builder.RemoteStatus != "running" {
		t.Errorf("live %v status %q: a live-only pass must still land locally", got.Builder.RemoteLive, got.Builder.RemoteStatus)
	}
}

// TestChainPullHaltedStaysRunningBehindMembers pins the kept guard: a halted
// view holds the caught-up rule, so a mirror whose builder cannot fetch stays
// running with nothing queued -- and a repeated pass over the same view
// writes nothing at all.
func TestChainPullHaltedStaysRunningBehindMembers(t *testing.T) {
	t.Parallel()

	fr := chainPullFake(chainPullView("shop", string(chain.StatusHalted), 1, 1, 0))
	fr.roundFileFunc = chainPullRoundFilesFail("shop", chainPullFiles())
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")
	writes := dbtest.CountWrites(t, rt.Store.StoresDir())

	pullRounds(t, rt, "shop")

	if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusRunning) {
		t.Errorf("mirror status = %q, want running: a halted view no longer settles a behind member", row.Status)
	}
	if pending := chainPendingChain(t, rt, "shop"); len(pending) != 0 {
		t.Fatalf("pending deliveries = %d, want none while the member is behind", len(pending))
	}

	row := chainStoredRow(t, rt, "shop")
	rev := chainBinding(t, rt, "shop-rev")
	before := writesPerTable(t, writes)
	pullRounds(t, rt, "shop")
	after := writesPerTable(t, writes)

	for _, tbl := range []string{"binding", "round", "event", "round_file", "chain", "session"} {
		if after[tbl] != before[tbl] {
			t.Errorf("rows written to %s = %d after, %d before: a repeated pass over a halted view writes nothing", tbl, after[tbl], before[tbl])
		}
	}
	if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusRunning) {
		t.Errorf("mirror status after a second pass = %q, want still running", row.Status)
	}
	if row2 := chainStoredRow(t, rt, "shop"); !row2.UpdatedAt.Equal(row.UpdatedAt) {
		t.Errorf("chain row updated_at = %v, want it stable at %v", row2.UpdatedAt, row.UpdatedAt)
	}
	if rev2 := chainBinding(t, rt, "shop-rev"); !rev2.UpdatedAt.Equal(rev.UpdatedAt) {
		t.Errorf("reviewer updated_at = %v, want it stable at %v", rev2.UpdatedAt, rev.UpdatedAt)
	}
}

// TestChainPullOfAnUnchangedWorkflowViewWritesNothing pins the no-op pass for
// a server that ships its workflow and engine state: the stored bytes are the
// view's own, so a repeated pass finds the chain row unchanged and writes
// nothing.
func TestChainPullOfAnUnchangedWorkflowViewWritesNothing(t *testing.T) {
	t.Parallel()

	view := chainPullView("shop", string(chain.StatusRunning), 1, 1, 0)
	fr := chainPullFake(view)
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")
	pullRounds(t, rt, "shop")
	row := chainStoredRow(t, rt, "shop")
	if len(row.WorkflowJSON) == 0 || len(row.StateJSON) == 0 {
		t.Fatal("the first pass stored no workflow or state to ship back")
	}
	view.Workflow, view.State = row.WorkflowJSON, row.StateJSON
	fr.getChainResp = view
	pullRounds(t, rt, "shop")

	writes := dbtest.CountWrites(t, rt.Store.StoresDir())
	before := writesPerTable(t, writes)
	pullRounds(t, rt, "shop")
	pullRounds(t, rt, "shop")
	after := writesPerTable(t, writes)
	for _, tbl := range []string{"binding", "round", "event", "round_file", "chain", "session"} {
		if after[tbl] != before[tbl] {
			t.Errorf("rows written to %s = %d after, %d before: an unchanged workflow view was rewritten", tbl, after[tbl], before[tbl])
		}
	}
}
