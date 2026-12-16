package db

import (
	"database/sql"
	"testing"
)

// TestRecordPutKeepsLink pins the link columns' write path: RecordPut stores
// the link on insert and on update, and an empty link is stored as NULL so a
// row with no link reads back with none.
func TestRecordPutKeepsLink(t *testing.T) {
	d := openTestDB(t)

	if _, err := d.RecordPut(Record{
		Owner: "", Name: "api", State: "active", Round: 1, CWD: "/work/api", JSON: "{}",
		LinkOrigin: "01SERVER", LinkID: "01SRVRECORD",
	}); err != nil {
		t.Fatalf("RecordPut insert: %v", err)
	}

	rec, ok, err := d.RecordGet("", "api")
	if err != nil || !ok {
		t.Fatalf("RecordGet: ok=%v err=%v", ok, err)
	}
	if rec.LinkOrigin != "01SERVER" || rec.LinkID != "01SRVRECORD" {
		t.Fatalf("link after insert = %q/%q, want the written link", rec.LinkOrigin, rec.LinkID)
	}

	// A second put for the same live row proves the UPDATE writes the columns
	// too, and an empty link clears them back to NULL.
	if _, err := d.RecordPut(Record{
		Owner: "", Name: "api", State: "active", Round: 2, CWD: "/work/api", JSON: "{}",
	}); err != nil {
		t.Fatalf("RecordPut update: %v", err)
	}
	rec, ok, err = d.RecordGet("", "api")
	if err != nil || !ok {
		t.Fatalf("RecordGet after update: ok=%v err=%v", ok, err)
	}
	if rec.LinkOrigin != "" || rec.LinkID != "" {
		t.Fatalf("link after update = %q/%q, want the cleared link", rec.LinkOrigin, rec.LinkID)
	}

	// The empty link is NULL on disk, not the empty string.
	var nullOrigin, nullID sql.Null[string]
	if err := d.Tx(func(tx *Tx) error {
		return tx.queryRow(`SELECT link_origin, link_id FROM binding_record WHERE name = ?`, "api").
			Scan(&nullOrigin, &nullID)
	}); err != nil {
		t.Fatalf("read raw columns: %v", err)
	}
	if nullOrigin.Valid || nullID.Valid {
		t.Fatalf("link columns = %q/%q, want NULL", nullOrigin.V, nullID.V)
	}
}
