//go:build unix

package store

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/flock"
)

// TestFilesAreHeldUntilTheirRowsAreCommitted pins how long a save keeps the removal of
// unused files away: from its first file to the end of the state lock, by which time
// every row is committed.
func TestFilesAreHeldUntilTheirRowsAreCommitted(t *testing.T) {
	s := newStore(t)
	b := save(t, s, newBinding("webshop", "/repo"))
	write(t, filepath.Join(s.OutDir("webshop"), "001-report.md"), "the report\n")
	folder := db.FilesDir(s.StoresDir())
	free := func() bool {
		t.Helper()
		f, err := os.OpenFile(filepath.Join(folder, filestore.LockName), os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		ok, err := flock.Try(f)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if err := s.WithLock(func(tx *Tx) error {
		if _, err := tx.SaveRoundFiles("webshop", 1); err != nil {
			return err
		}
		if free() {
			t.Error("a file without a row is not held")
		}
		b.Round = 2
		if err := tx.Save(b); err != nil {
			return err
		}
		if free() {
			t.Error("the hold ended before the state lock")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !free() {
		t.Error("the hold outlives the state lock")
	}
	if err := filepath.WalkDir(folder, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err == nil && info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s has mode %v, open to others", path, info.Mode())
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
