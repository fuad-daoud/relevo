package relevo

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/mastermind"
)

// testGateStore is a machine's own gates over a t.TempDir() database, with the handle
// itself for a test that needs the server's beside them.
type testGateStore struct {
	availability.GateStore
	d *db.DB
}

// testGates returns a Runtime's Gates field. A Runtime that shows a history needs the
// same database as its History.
func testGates(t *testing.T) testGateStore {
	t.Helper()
	d := testHistoryDB(t)
	return testGateStore{GateStore: availability.MachineGates(d), d: d}
}

// testHistoryDB returns the handle a Runtime's History field binds.
func testHistoryDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "01ORIGIN"})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// testSecretDB returns a real t.TempDir() database, the machine database the
// secret store and the run log live in.
func testSecretDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "01MACHINE"})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// testMasterMinds returns a mastermind registry over a fresh temp database.
func testMasterMinds(t *testing.T) *mastermind.DBRegistry {
	t.Helper()
	return &mastermind.DBRegistry{
		KV:  db.TxKV{DB: testSecretDB(t)},
		Now: time.Now,
	}
}

// failRecordGates is a GateStore that cannot store a new entry.
type failRecordGates struct{ availability.GateStore }

func (failRecordGates) Record(...availability.Entry) error { return errors.New("record failed") }

// loadLedger reads a runtime's ledger for assertions.
func loadLedger(t *testing.T, rt Runtime) availability.Ledger {
	t.Helper()
	l, err := availability.LoadLedger(rt.Gates)
	if err != nil {
		t.Fatalf("LoadLedger: %v", err)
	}
	return l
}
