package installation_test

import (
	"os"
	"path/filepath"
	"testing"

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
