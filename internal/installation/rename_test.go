package installation_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
)

// TestRenameKeepsTheID pins that only the label moves, that the file stays owner-only and that
// nothing is left beside it.
func TestRenameKeepsTheID(t *testing.T) {
	root := t.TempDir()
	was, err := installation.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := installation.Rename(root, "attic"); err != nil {
		t.Fatal(err)
	}
	got, ok, err := installation.Read(root)
	if err != nil || !ok || got.ID != was.ID || got.Label != "attic" || !got.CreatedAt.Equal(was.CreatedAt) {
		t.Errorf("Read = %+v, %t, %v, want %+v under another name", got, ok, err, was)
	}
	info, err := os.Stat(filepath.Join(root, installation.FileName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", info.Mode(), err)
	}
	if files, err := os.ReadDir(root); err != nil || len(files) != 1 {
		t.Errorf("the root has %v, %v", files, err)
	}
}

// TestRenameMakesNoInstallation pins a root without one, and one that cannot be written: the
// id that is there stays.
func TestRenameMakesNoInstallation(t *testing.T) {
	root := t.TempDir()
	if err := installation.Rename(root, "attic"); err == nil {
		t.Error("a root without an installation is renamed")
	}
	if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
		t.Errorf("the root has %v, %v", files, err)
	}
	if os.Getuid() == 0 {
		t.Skip("root writes everywhere")
	}
	was, err := installation.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
	if err := installation.Rename(root, "attic"); err == nil {
		t.Error("a root that cannot be written is renamed")
	}
	if got, _, err := installation.Read(root); err != nil || got != was {
		t.Errorf("Read = %+v, %v, want %+v", got, err, was)
	}
}

// TestTheIdentityOfNewStoresIsTakenOver pins that stores which came with an identity give it to
// the root, whoever asks first, and once.
func TestTheIdentityOfNewStoresIsTakenOver(t *testing.T) {
	for name, ask := range map[string]func(root string) error{
		"Read":   func(root string) error { _, _, err := installation.Read(root); return err },
		"Load":   func(root string) error { _, err := installation.Load(root); return err },
		"Rename": func(root string) error { return installation.Rename(root, "laptop") },
	} {
		root := t.TempDir()
		if _, err := installation.Mint(root, "laptop"); err != nil {
			t.Fatal(err)
		}
		stores := db.StoresDir(root)
		is, err := installation.Mint(stores, "laptop")
		if err != nil {
			t.Fatal(err)
		}
		if err := ask(root); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		got, ok, err := installation.Read(root)
		if err != nil || !ok || got.ID != is.ID {
			t.Errorf("%s: the root is %+v, %v, want %s", name, got, err, is.ID)
		}
		if _, err := os.Stat(filepath.Join(stores, installation.FileName)); !os.IsNotExist(err) {
			t.Errorf("%s: the stores still have it: %v", name, err)
		}
	}
}

// TestAnIdentityThatCannotBeTakenOverIsAnError keeps new stores from being used as the machine
// that was here before.
func TestAnIdentityThatCannotBeTakenOverIsAnError(t *testing.T) {
	root := t.TempDir()
	if _, err := installation.Mint(db.StoresDir(root), "laptop"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, installation.FileName, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, ask := range map[string]func() error{
		"Read":   func() error { _, _, err := installation.Read(root); return err },
		"Rename": func() error { return installation.Rename(root, "laptop") },
	} {
		if err := ask(); err == nil || !strings.Contains(err.Error(), "take over") {
			t.Errorf("%s = %v", name, err)
		}
	}
}

// TestReadNeedsNoRename asks where a rename is refused before the system looks for the file:
// between two file systems, as in a root that is mounted read-only.
func TestReadNeedsNoRename(t *testing.T) {
	root := t.TempDir()
	was, err := installation.Mint(root, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev", db.StoresDir(root)); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := installation.Read(root); err != nil || !ok || got.ID != was.ID {
		t.Errorf("Read = %+v, %t, %v, want %s", got, ok, err, was.ID)
	}
}

// TestManyReadersTakeOverOneIdentity pins that who comes second is no error.
func TestManyReadersTakeOverOneIdentity(t *testing.T) {
	for range 50 {
		root := t.TempDir()
		is, err := installation.Mint(db.StoresDir(root), "laptop")
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var all sync.WaitGroup
		for range 8 {
			all.Go(func() {
				<-start
				if got, ok, err := installation.Read(root); err != nil || !ok || got.ID != is.ID {
					t.Errorf("Read = %+v, %t, %v, want %s", got, ok, err, is.ID)
				}
			})
		}
		close(start)
		all.Wait()
	}
}
