package dbtest

import (
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/flock"
)

// TestCheckLockOrderNamesABreach pins what dbtest.Main acts on: a breach that
// stays in the record fails the binary, and one LockOrderBreaches took does not.
func TestCheckLockOrderNamesABreach(t *testing.T) {
	watchLockOrder()
	t.Cleanup(func() { flock.SetObserver(nil) })
	d, err := db.Open(filepath.Join(t.TempDir(), "relevo.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	breach := func() {
		err := d.Tx(func(*db.Tx) error {
			release, err := flock.Acquire(t.Context(), filepath.Join(t.TempDir(), storeLockName), 0)
			if err == nil {
				release()
			}
			return err
		})
		if err != nil {
			t.Fatalf("Tx: %v", err)
		}
	}

	if got := LockOrderBreaches(breach); len(got) != 1 {
		t.Errorf("LockOrderBreaches = %d stacks, want 1", len(got))
	}
	if code := checkLockOrder(); code != 0 {
		t.Errorf("checkLockOrder with an empty record = %d, want 0", code)
	}

	breach()
	if code := checkLockOrder(); code != 1 {
		t.Errorf("checkLockOrder with a breach = %d, want 1", code)
	}
	lockOrder.breaches = nil
}
