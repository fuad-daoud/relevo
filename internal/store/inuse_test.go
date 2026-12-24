package store

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/flock"
)

// free reports whether the stores under root can be replaced now.
func free(t *testing.T, root string) bool {
	t.Helper()
	release, err := flock.Acquire(context.Background(), InUseLock(root), time.Millisecond)
	if err == nil {
		release()
	} else if !errors.Is(err, flock.ErrTimeout) {
		t.Fatal(err)
	}
	return err == nil
}

// TestOpenStoresAreInUseUntilTheyAreClosed pins the lock that keeps the stores from being
// replaced under a process that writes.
func TestOpenStoresAreInUseUntilTheyAreClosed(t *testing.T) {
	root := t.TempDir()
	var open []*db.DB
	for range 2 {
		d, err := OpenStores(root, 0)
		if err != nil {
			t.Fatal(err)
		}
		open = append(open, d)
	}
	for _, d := range open {
		if free(t, root) {
			t.Error("the stores can be replaced while they are open")
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if !free(t, root) {
		t.Error("the stores are in use after they were closed")
	}
}

func TestStoresThatAreBeingReplacedAreBusy(t *testing.T) {
	root := t.TempDir()
	release, err := flock.Acquire(context.Background(), InUseLock(root), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := OpenStores(root, 10*time.Millisecond); !errors.Is(err, db.ErrBusy) || !strings.Contains(err.Error(), "relevo machine renew") {
		t.Errorf("OpenStores = %v", err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
		t.Errorf("it made %v, %v", entries, err)
	}
}

// TestStoresThatDoNotOpenAreNotInUse has an identity and a database that cannot be read.
func TestStoresThatDoNotOpenAreNotInUse(t *testing.T) {
	for name, spoil := range map[string]func(root string) error{
		"identity": func(root string) error { return os.WriteFile(root+"/installation.json", []byte("{"), 0o600) },
		"database": func(root string) error {
			return errors.Join(os.MkdirAll(db.StoresDir(root), 0o700), os.WriteFile(db.SharedPath(db.StoresDir(root)), []byte("no database at all"), 0o600))
		},
	} {
		root := t.TempDir()
		if err := spoil(root); err != nil {
			t.Fatal(err)
		}
		if d, err := OpenStores(root, 0); err == nil {
			_ = d.Close()
			t.Errorf("%s: the stores opened", name)
		}
		if !free(t, root) {
			t.Errorf("%s: the stores are in use", name)
		}
	}
}
