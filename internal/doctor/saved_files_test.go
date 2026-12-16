package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/filestore"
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
