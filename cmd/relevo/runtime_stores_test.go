package main

import (
	"os"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/delivery"
	"github.com/fuad-daoud/relevo/internal/mastermind"
	"github.com/fuad-daoud/relevo/internal/relevo"
)

// storesRuntime builds a runtime over the stores of a fresh root, the shape the
// daemon and a verb both get.
func storesRuntime(t *testing.T) (relevo.Runtime, *db.DB) {
	t.Helper()
	root := t.TempDir()
	d, err := openDBDirect(root)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	rt, err := newRuntimeOn(root, d)
	if err != nil {
		t.Fatalf("newRuntimeOn: %v", err)
	}
	return rt, d
}

// TestTheRuntimeKeepsThisMachinesRecordsPrivate pins that what each of the
// runtime's surfaces writes about this machine -- a pid, a directory, a hook's
// output -- reads back through it and is a row of the private database.
func TestTheRuntimeKeepsThisMachinesRecordsPrivate(t *testing.T) {
	rt, d := storesRuntime(t)
	const id = "mm_abcdefgh2345"
	now := time.Now().UTC()

	if err := rt.Channels.Write(delivery.Claim{MasterMind: id, PID: os.Getpid(), StartedAt: now, SeenAt: now}, now); err != nil {
		t.Fatalf("write a claim: %v", err)
	}
	if back, err := rt.Channels.Live(id, now); err != nil || back == nil || back.PID != os.Getpid() {
		t.Errorf("Live = %+v, %v, want the claim", back, err)
	}
	if err := rt.Waits.Write(delivery.WaitClaim{Name: "waiting-name", PID: 4242, SeenAt: now}, now); err != nil {
		t.Fatalf("write a wait claim: %v", err)
	}
	if _, err := rt.MasterMinds.Create(mastermind.Record{ID: id, Name: "build", HarnessKind: "claude", SessionID: "ses_abc", CWD: "/work/build"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if back, err := rt.MasterMinds.Get(id); err != nil || back.Name != "build" || back.CWD != "/work/build" {
		t.Errorf("Get = %+v, %v, want the record", back, err)
	}

	raw := dbtest.RawOpen(t, db.PrivatePath(d.Dir()))
	for _, key := range []string{"claim/" + id, "wait/waiting-name", "mastermind/" + id} {
		var n int
		if err := raw.QueryRow(`SELECT count(*) FROM kv WHERE key = ?`, key).Scan(&n); err != nil || n != 1 {
			t.Errorf("private kv holds %d rows of %s, %v, want 1", n, key, err)
		}
	}
}

// TestTheRuntimeWritesAvailabilityWhereItIsRead pins the ledger and the history
// the runtime wires: what one surface stores, the other handle reads.
func TestTheRuntimeWritesAvailabilityWhereItIsRead(t *testing.T) {
	rt, d := storesRuntime(t)
	entry := availability.Entry{Kind: availability.RateLimited, Subject: "anthropic", At: time.Now(), Source: "relevo"}
	if err := availability.SaveLedger(rt.Gates, availability.Ledger{Entries: []availability.Entry{entry}}); err != nil {
		t.Fatalf("SaveLedger: %v", err)
	}
	if l, err := availability.LoadLedger(d); err != nil || len(l.Entries) != 1 {
		t.Errorf("LoadLedger = %+v, %v, want the entry", l, err)
	}

	row := db.AvailabilityEvent{
		ID: db.NewID(), AtMS: db.UnixMS(time.Now()), Kind: "rate_limited", Provider: "anthropic", Source: "planner",
	}
	if err := rt.History.InsertAvailabilityEvent(d.Machine(), row); err != nil {
		t.Fatalf("write a history row: %v", err)
	}
	if rows, err := d.AvailabilityEvents(0); err != nil || len(rows) != 1 || rows[0].ID != row.ID {
		t.Errorf("rows = %+v, %v, want the one the runtime wrote", rows, err)
	}
}

// TestTheReadOnlyConfigLoadReadsTheStores pins the peek path: a peek that read no
// config would report a configured machine as one that is not.
func TestTheReadOnlyConfigLoadReadsTheStores(t *testing.T) {
	root := t.TempDir()
	d, err := openDBDirect(root)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := d.Tx(func(tx *db.Tx) error {
		return tx.SettingPut(db.Setting{Key: "candidates/m",
			Value: []byte(`{"harness":"claude","provider":"p","model":"m","roles":["builder"]}`)})
	}); err != nil {
		t.Fatalf("seed candidates: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	L, err := loadConfigReadOnly(root, t.TempDir())
	if err != nil {
		t.Fatalf("loadConfigReadOnly: %v", err)
	}
	if L.Candidates.Len() != 1 {
		t.Errorf("candidates = %d, want the one stored", L.Candidates.Len())
	}
}
