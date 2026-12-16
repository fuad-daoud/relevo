package db

import "testing"

// TestForeignRecordFindsWhoeverWritesIt pins the one read of a record that does not
// ask who writes it: it names the creator and the writer of a live record, under its
// owner alone, and an archived or unknown name is not found.
func TestForeignRecordFindsWhoeverWritesIt(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	id, err := d.RecordPut(Record{Name: "webshop", State: "open", Round: 1, CWD: "/repo", JSON: "{}"})
	if err != nil {
		t.Fatalf("RecordPut: %v", err)
	}
	execRaw(t, d, `UPDATE binding_record SET machine = 'workshop-id' WHERE id = ?`, id)

	if _, live, err := d.RecordGet("", "webshop"); err != nil || live {
		t.Fatalf("RecordGet = %v, %v, want a record another machine writes left out", live, err)
	}
	got, found, err := d.ForeignRecord("", "webshop")
	if want := (ForeignRecord{ID: id, Creator: d.Machine(), Writer: "workshop-id"}); err != nil || !found || got != want {
		t.Errorf("ForeignRecord = %+v, %v, %v, want %+v", got, found, err, want)
	}
	if _, found, err := d.ForeignRecord("someone", "webshop"); err != nil || found {
		t.Errorf("ForeignRecord under another owner = %v, %v, want not found", found, err)
	}
	execRaw(t, d, `UPDATE binding_record SET archived_at = '2026-01-01T00:00:00Z' WHERE id = ?`, id)
	if _, found, err := d.ForeignRecord("", "webshop"); err != nil || found {
		t.Errorf("ForeignRecord of an archived record = %v, %v, want not found", found, err)
	}
}
