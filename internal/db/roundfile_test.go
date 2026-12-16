package db

import (
	"database/sql"
	"strings"
	"testing"
	"time"
)

// aHash is a file hash made of one character.
func aHash(c string) string { return strings.Repeat(c, 64) }

// putRow writes one file's row, of a binding that it makes when there is none.
func putRow(t *testing.T, d *DB, bindingID string, f RoundFile) (changed bool) {
	t.Helper()
	if _, ok, err := d.BindingByID(bindingID); err != nil {
		t.Fatalf("BindingByID: %v", err)
	} else if !ok {
		b := newTestBinding(bindingID, repoSeenAt)
		b.ID = bindingID
		saveBinding(t, d, b)
	}
	if err := d.Tx(func(tx *Tx) error {
		var err error
		changed, err = tx.RoundFilePut(bindingID, f)
		return err
	}); err != nil {
		t.Fatalf("RoundFilePut: %v", err)
	}
	return changed
}

// TestRoundFilePutGetList pins the contract: a row reads back whole under (binding,
// name), with the file's own mtime, the list is sorted by name, and a second put of
// a name replaces its row.
func TestRoundFilePutGetList(t *testing.T) {
	d := openTestDB(t)
	mtime := time.Date(2026, 9, 24, 10, 11, 12, 123456789, time.UTC)
	report := RoundFile{Name: "003-report.md", Round: 3, Hash: aHash("a"), Bytes: 36, MTime: mtime}
	log := RoundFile{Name: "003-builder.log", Round: 3, Hash: aHash("b"), MTime: mtime}
	if !putRow(t, d, "b1", report) || !putRow(t, d, "b1", log) {
		t.Error("a new name is no change")
	}

	if got, ok, err := d.RoundFileGet("b1", report.Name); err != nil || !ok || got != report {
		t.Errorf("RoundFileGet = %+v, %v, %v; want %+v", got, ok, err, report)
	}
	if _, ok, err := d.RoundFileGet("b1", "003-missing.md"); err != nil || ok {
		t.Errorf("RoundFileGet(missing) = %v, %v; want false", ok, err)
	}
	if got, err := d.RoundFileList("b1"); err != nil || len(got) != 2 || got[0] != log || got[1] != report {
		t.Errorf("RoundFileList = %+v, %v; want the log and the report", got, err)
	}
	if got, err := d.RoundFileList("b2"); err != nil || len(got) != 0 {
		t.Errorf("RoundFileList of another binding = %+v, %v; want none", got, err)
	}
}

// TestRoundFilePutTellsAChangeFromATouch pins what changed means: other contents
// under the name. A moved mtime alone is stored, so that the next look at the disk
// finds nothing new, and is no change.
func TestRoundFilePutTellsAChangeFromATouch(t *testing.T) {
	d := openTestDB(t)
	f := RoundFile{Name: "001-gate.log", Round: 1, Hash: aHash("a"), Bytes: 1, MTime: time.Unix(100, 0).UTC()}
	putRow(t, d, "b1", f)

	f.MTime = f.MTime.Add(time.Nanosecond)
	if putRow(t, d, "b1", f) {
		t.Error("a touched file counts as changed")
	}
	if got, _, err := d.RoundFileGet("b1", f.Name); err != nil || got != f {
		t.Errorf("after a touch: %+v, %v; want %+v", got, err, f)
	}

	f.Hash, f.Bytes = aHash("b"), 2
	if !putRow(t, d, "b1", f) {
		t.Error("other contents do not count as changed")
	}
	if got, err := d.RoundFileList("b1"); err != nil || len(got) != 1 || got[0] != f {
		t.Errorf("after a change: %+v, %v; want only %+v", got, err, f)
	}
}

// TestAFileRowNeedsItsBinding pins that no file can be left without the binding whose
// history it is in.
func TestAFileRowNeedsItsBinding(t *testing.T) {
	d := openTestDB(t)
	f := RoundFile{Name: "001-done", Round: 1, Hash: aHash("a"), MTime: time.Now()}
	if err := d.Tx(func(tx *Tx) error { _, err := tx.RoundFilePut("nobody", f); return err }); err == nil {
		t.Error("a file of no binding was taken")
	}
}

func TestFileUsed(t *testing.T) {
	d := openTestDB(t)
	putRow(t, d, "b1", RoundFile{Name: "001-done", Round: 1, Hash: aHash("a"), MTime: time.Now()})
	putRow(t, d, "b2", RoundFile{Name: "001-done", Round: 1, Hash: aHash("a"), MTime: time.Now()})
	for hash, want := range map[string]bool{aHash("a"): true, aHash("b"): false} {
		if used, err := d.FileUsed(hash); err != nil || used != want {
			t.Errorf("FileUsed(%.4s) = %v, %v; want %v", hash, used, err, want)
		}
	}
}

// TestARoundFileRowThatCannotBeReadIsAnError keeps a broken index from reading as
// one without the file.
func TestARoundFileRowThatCannotBeReadIsAnError(t *testing.T) {
	d := openTestDB(t)
	f := RoundFile{Name: "001-done", Round: 1, Hash: aHash("a"), MTime: time.Now()}
	putRow(t, d, "b1", f)
	if _, err := d.sqlDB.Exec(`UPDATE round_file SET mtime = 'never'`); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := d.RoundFileGet("b1", f.Name); err == nil || ok {
		t.Errorf("RoundFileGet = %v, %v; want an error", ok, err)
	}
	if _, err := d.RoundFileList("b1"); err == nil {
		t.Error("RoundFileList read a row without a time")
	}

	if _, err := d.sqlDB.Exec(`DROP TABLE round_file`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RoundFileList("b1"); err == nil {
		t.Error("RoundFileList read a table that is gone")
	}
	if _, err := d.FileUsed(f.Hash); err == nil {
		t.Error("FileUsed answered without its table")
	}
	if err := d.Tx(func(tx *Tx) error { _, err := tx.RoundFilePut("b1", f); return err }); err == nil {
		t.Error("RoundFilePut wrote to a table that is gone")
	}
}

// TestTheFileIndexUsesItsIndexes keeps a collection over every stored file, and a
// look at one round, from reading the whole table each time.
func TestTheFileIndexUsesItsIndexes(t *testing.T) {
	d := openTestDB(t)
	for query, index := range map[string]string{
		`SELECT 1 FROM round_file WHERE hash = 'x'`:                        "round_file_hash",
		`SELECT name FROM round_file WHERE binding_id = 'x' AND round = 1`: "round_file_round",
	} {
		var id, parent, unused int
		var detail sql.Null[string]
		if err := d.sqlDB.QueryRow(`EXPLAIN QUERY PLAN `+query).Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(detail.V, index) {
			t.Errorf("%s: %s, want %s", query, detail.V, index)
		}
	}
}
