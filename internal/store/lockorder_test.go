package store

import (
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// TestNoStoreLockInsideATransaction pins the one order of the two locks: the
// store's, then the database's. dbtest.Main fails every database-backed suite
// in which a test takes them the other way; this test proves that watch sees the
// wrong order and lets the right one pass.
func TestNoStoreLockInsideATransaction(t *testing.T) {
	s := New(t.TempDir())
	d, err := s.DB()
	if err != nil {
		t.Fatalf("DB: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	save := func() error {
		return s.WithLock(func(tx *Tx) error { return nil })
	}

	right := dbtest.LockOrderBreaches(func() {
		err = s.WithLock(func(*Tx) error { return d.Tx(func(*db.Tx) error { return nil }) })
	})
	if err != nil {
		t.Fatalf("store lock, then transaction: %v", err)
	}
	if len(right) != 0 {
		t.Errorf("the right order was caught:\n%s", right[0])
	}

	wrong := dbtest.LockOrderBreaches(func() {
		err = d.Tx(func(*db.Tx) error { return save() })
	})
	if err != nil {
		t.Fatalf("transaction, then store lock: %v", err)
	}
	if len(wrong) != 1 {
		t.Errorf("the wrong order was caught %d times, want 1", len(wrong))
	}
}
