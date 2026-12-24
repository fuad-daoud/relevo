package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// TestAnOlderRelevosRootIsLeftAlone pins both ways into the databases on a root
// that still holds an older relevo's: a write makes nothing, not even the file
// that names this machine, and a read is the error and never "no rows".
func TestAnOlderRelevosRootIsLeftAlone(t *testing.T) {
	root := t.TempDir()
	old := filepath.Join(root, "relevo.db")
	if err := os.WriteFile(old, []byte("an older relevo's rows"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := storeAt(t, root)
	if _, err := st.DBIfExists(); !errors.Is(err, db.ErrConvertFirst) {
		t.Errorf("DBIfExists = %v, want ErrConvertFirst", err)
	}
	if list, err := st.List(); !errors.Is(err, db.ErrConvertFirst) {
		t.Errorf("List = %v, %v, want ErrConvertFirst", list, err)
	}
	if _, err := st.DB(); !errors.Is(err, db.ErrConvertFirst) {
		t.Errorf("DB = %v, want ErrConvertFirst", err)
	}
	left, err := os.ReadDir(root)
	if err != nil || len(left) != 1 || left[0].Name() != "relevo.db" {
		t.Errorf("the root holds %v, %v, want only the old database", left, err)
	}
	if body, err := os.ReadFile(old); err != nil || string(body) != "an older relevo's rows" {
		t.Errorf("the old database reads %q, %v, want it untouched", body, err)
	}
}
