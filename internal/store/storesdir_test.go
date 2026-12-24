package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
)

// TestNoBindingCanTakeTheStoresFolder pins that the folder of the databases has a
// name ValidName refuses: a binding's directory is removed with the binding, so
// one that shared the folder would take every record with it.
func TestNoBindingCanTakeTheStoresFolder(t *testing.T) {
	s := storeAt(t, t.TempDir())
	name := filepath.Base(s.StoresDir())
	if s.Dir(name) != s.StoresDir() {
		t.Fatalf("StoresDir = %s, want it directly under the root %s", s.StoresDir(), s.Root())
	}
	if err := ValidName(name); !errors.Is(err, ErrInvalidName) {
		t.Errorf("ValidName(%q) = %v, want ErrInvalidName", name, err)
	}
}

// TestRemovingABindingKeepsTheDatabases pins it from the other side, with the
// name a branch feat/stores gives its binding.
func TestRemovingABindingKeepsTheDatabases(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remove func(*Store) error
	}{
		{"delete", func(s *Store) error { return s.Delete("stores") }},
		{"archive", func(s *Store) error { _, err := s.Archive("stores"); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			s := storeAt(t, root)
			for _, name := range []string{"api", "stores"} {
				if err := s.Save(newBinding(name, "/repo/"+name)); err != nil {
					t.Fatalf("Save %s: %v", name, err)
				}
			}
			if err := tc.remove(s); err != nil {
				t.Fatalf("remove: %v", err)
			}
			for _, path := range []string{db.SharedPath(s.StoresDir()), db.PrivatePath(s.StoresDir())} {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("a database is gone with the binding: %v", err)
				}
			}
			left, err := storeAt(t, root).List()
			if err != nil || len(left) != 1 || left[0].Name != "api" {
				t.Errorf("a new store lists %+v, %v, want only api", left, err)
			}
		})
	}
}

// TestTheFirstOpenNamesThisMachine pins that the open that makes the databases
// records the machine with its label: until a daemon starts, nothing else would
// give the row a name a person can read.
func TestTheFirstOpenNamesThisMachine(t *testing.T) {
	root := t.TempDir()
	// A label of its own, because a host may have no name and so an empty label.
	file := `{"id":"01HQ0000000000000000000000","label":"laptop"}`
	if err := os.WriteFile(filepath.Join(root, installation.FileName), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := OpenStores(root, 0)
	if err != nil {
		t.Fatalf("OpenStores: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	list, err := d.InstallationList()
	if err != nil || len(list) != 1 || list[0].ID != "01HQ0000000000000000000000" || list[0].Label != "laptop" {
		t.Errorf("InstallationList = %+v, %v, want one row with the file's id and label", list, err)
	}
}
