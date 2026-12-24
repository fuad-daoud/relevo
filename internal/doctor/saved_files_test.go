package doctor

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/machinesync"
)

func TestDoctorCountsUnusedAndDamagedFiles(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	folder := db.FilesDir(d.Dir())
	want := func(severity Severity, detail string) {
		t.Helper()
		c := savedFilesCheck(d)
		if c.Name != "saved files" || c.Severity != severity || c.Detail != detail || c.ProbeFailed {
			t.Errorf("check = %+v, want %v with %q", c, severity, detail)
		}
	}
	want(SevOK, "0 file(s), 0 damaged; no round names 0 of them (0 B)")
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Errorf("doctor made the folder: %v", err)
	}

	files, err := filestore.Open(folder)
	if err != nil {
		t.Fatal(err)
	}
	put := func(body string) string {
		t.Helper()
		hash, _, err := files.Put(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	used := put("named")
	if err := d.Tx(func(tx *db.Tx) error {
		if err := tx.BindingSave(db.BindingWrite{Binding: db.Binding{ID: "b", Name: "api", State: "active", CreatedAt: time.Now(), Doc: "{}"}}); err != nil {
			return err
		}
		_, err := tx.RoundFilePut("b", db.RoundFile{Name: "001-report.md", Round: 1, Hash: used, Bytes: 5, MTime: time.Now()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	put("no row")
	want(SevOK, "2 file(s), 0 damaged; no round names 1 of them (6 B)")

	// Too short to be packed, so it lies there as it is.
	path := filepath.Join(folder, used[:2], used)
	if err := os.WriteFile(path, []byte("NAMED"), 0o600); err != nil {
		t.Fatal(err)
	}
	want(SevWarn, "2 file(s), 1 damaged; no round names 1 of them (6 B); a damaged file is not shown, and only a copy of "+folder+" brings it back")
	if body, err := os.ReadFile(path); err != nil || string(body) != "NAMED" {
		t.Errorf("doctor changed the damaged file: %q, %v", body, err)
	}

	// A file that is gone is found by the row that names it.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	const missing = "1 file(s), 0 damaged; no round names 1 of them (6 B); 1 that rounds name are missing; a damaged or missing file is not shown, and "
	want(SevWarn, missing+"only a copy of "+folder+" brings it back")
	if n, err := d.SyncNotes(); err != nil || len(n.Wanted) != 0 {
		t.Errorf("a machine alone looks for %v, %v", n.Wanted, err)
	}
	if err := d.Private().Tx(func(tx *db.Tx) error { return tx.PeerPut(db.Peer{Machine: "01ZEN", PairedAt: time.Now()}) }); err != nil {
		t.Fatal(err)
	}
	want(SevWarn, missing+"the next exchange with another machine brings it back if that one has it")
	if n, err := d.SyncNotes(); err != nil || !slices.Equal(n.Wanted, []string{used}) {
		t.Errorf("the exchanges look for %v, %v, want the lost file", n.Wanted, err)
	}
	if err := d.KVPut("sync.notes", []byte("[]")); err != nil {
		t.Fatal(err)
	}
	want(SevWarn, missing+"only a copy of "+folder+" brings it back")

	failed := func(when string) {
		t.Helper()
		if c := savedFilesCheck(d); c.Severity != SevWarn || !c.ProbeFailed || c.Detail == "" {
			t.Errorf("%s the check is %+v, want a failed probe", when, c)
		}
	}
	if _, err := dbtest.RawOpen(t, db.SharedPath(d.Dir())).Exec(`DROP TABLE round_file`); err != nil {
		t.Fatal(err)
	}
	failed("without an index")
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(folder, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	failed("with no folder but a file")
}

// TestEachOfManyLostFilesIsLookedForInTurn loses more files than are looked for at once. Doctor
// says how many are, and running it again has the others looked for too.
func TestEachOfManyLostFilesIsLookedForInTurn(t *testing.T) {
	t.Parallel()
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	const lost = 3 * machinesync.MaxWanted
	if err := d.Tx(func(tx *db.Tx) error {
		if err := tx.BindingSave(db.BindingWrite{Binding: db.Binding{ID: "b", Name: "api", State: "active", CreatedAt: time.Now(), Doc: "{}"}}); err != nil {
			return err
		}
		for i := range lost {
			f := db.RoundFile{Name: fmt.Sprintf("%03d-report.md", i), Round: i, Hash: fmt.Sprintf("%064x", i), Bytes: 5, MTime: time.Now()}
			if _, err := tx.RoundFilePut("b", f); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.Private().Tx(func(tx *db.Tx) error { return tx.PeerPut(db.Peer{Machine: "01ZEN", PairedAt: time.Now()}) }); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for runs := 0; len(seen) < lost; runs++ {
		if runs == 300 {
			t.Fatalf("after %d runs %d of %d files were looked for", runs, len(seen), lost)
		}
		if c := savedFilesCheck(d); !strings.HasSuffix(c.Detail, "; 256 of the 768 are looked for now, and others each time doctor runs") {
			t.Fatalf("check = %+v", c)
		}
		n, err := d.SyncNotes()
		if err != nil || len(n.Wanted) != machinesync.MaxWanted {
			t.Fatalf("%d files are looked for, %v", len(n.Wanted), err)
		}
		for _, hash := range n.Wanted {
			seen[hash] = true
		}
	}
}
