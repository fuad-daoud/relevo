package dbtest

import (
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/flock"
)

// TestAStoreLockInsideATransactionIsABreach pins what dbtest.Main acts on: a breach that
// stays in the record fails the binary, and one LockOrderBreaches took does not.
func TestAStoreLockInsideATransactionIsABreach(t *testing.T) {
	watchLockOrder()
	t.Cleanup(func() { flock.SetObserver(nil) })
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{})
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
	files, err := filestore.Open(db.FilesDir(d.Dir()))
	if err != nil {
		t.Fatal(err)
	}
	hold := func() {
		if err := d.Tx(func(*db.Tx) error {
			release, err := files.Hold()
			if err == nil {
				release()
			}
			return err
		}); err != nil {
			t.Fatalf("Tx: %v", err)
		}
	}
	if got := LockOrderBreaches(hold); len(got) != 1 {
		t.Errorf("LockOrderBreaches = %d stacks for the files lock, want 1", len(got))
	}
	if code := lockOrder.check(); code != 0 {
		t.Errorf("check with an empty record = %d, want 0", code)
	}

	breach()
	if code := lockOrder.check(); code != 1 {
		t.Errorf("check with a breach = %d, want 1", code)
	}
	lockOrder.breaches = nil
}
