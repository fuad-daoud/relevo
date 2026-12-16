package ingest

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// openStores opens a machine's two databases, as every daemon does.
func openStores(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "01MACHINE"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestIngestResumesFromItsCursor(t *testing.T) {
	d := openStores(t)
	dir := copyFixture(t)
	if _, err := Ingest(context.Background(), DirSource(dir), d, Deps{}); err != nil {
		t.Fatalf("first Ingest: %v", err)
	}
	if stats, err := d.Stats(); err != nil || stats.Rows["ingest_cursor"] == 0 {
		t.Fatalf("after an ingest the cursors are %v, err %v; want one", stats.Rows, err)
	}
	again, err := Ingest(context.Background(), DirSource(dir), d, Deps{})
	if err != nil {
		t.Fatalf("second Ingest: %v", err)
	}
	if again != (Stats{}) {
		t.Errorf("second Ingest Stats = %+v, want zero", again)
	}
}

// TestAnIngestThatFailsSavesNoCursor pins that the cursor and the rows it stands
// for are one write: a cursor that outlived its rows would skip their lines for
// good.
func TestAnIngestThatFailsSavesNoCursor(t *testing.T) {
	d := openStores(t)
	src := DirSource(copyFixture(t))
	raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
	if _, err := raw.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON round BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatalf("add the trigger: %v", err)
	}
	if _, err := Ingest(context.Background(), src, d, Deps{}); err == nil {
		t.Fatal("Ingest = nil, want the refused round")
	}
	_, key := sourceOpener(src, "log.jsonl")
	if _, found, err := d.Cursor(key); err != nil || found {
		t.Errorf("after a failed ingest the cursor is there = %v, err %v; want none", found, err)
	}
}

// A cursor that is behind the rows re-reads lines whose events are already in, and
// must add none of them twice.
func TestIngestFromTheStartAddsNoEventTwice(t *testing.T) {
	d := openStores(t)
	dir := copyFixture(t)
	if _, err := Ingest(context.Background(), DirSource(dir), d, Deps{}); err != nil {
		t.Fatalf("first Ingest: %v", err)
	}
	before, err := d.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	_, key := sourceOpener(DirSource(dir), "log.jsonl")
	if err := d.SaveCursor(db.Cursor{Source: key}); err != nil {
		t.Fatalf("rewind the cursor: %v", err)
	}
	if _, err := Ingest(context.Background(), DirSource(dir), d, Deps{}); err != nil {
		t.Fatalf("second Ingest: %v", err)
	}
	after, err := d.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if after.Rows["event"] != before.Rows["event"] {
		t.Errorf("event rows = %d after a replay, want %d", after.Rows["event"], before.Rows["event"])
	}
}

// A start can resume from an older cursor than the last ingest saved. The lines
// re-read from there are already in, and must change no round.
func TestIngestFromAnOlderCursorChangesNoRound(t *testing.T) {
	d := openStores(t)
	dir := copyFixture(t)
	logPath := filepath.Join(dir, "log.jsonl")
	full, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	lines := bytes.SplitAfter(full, []byte("\n"))
	if err := os.WriteFile(logPath, bytes.Join(lines[:len(lines)/2], nil), 0o644); err != nil {
		t.Fatalf("truncate log: %v", err)
	}
	src := DirSource(dir)
	if _, err := Ingest(context.Background(), src, d, Deps{}); err != nil {
		t.Fatalf("first Ingest: %v", err)
	}
	_, key := sourceOpener(src, "log.jsonl")
	older, found, err := d.Cursor(key)
	if err != nil || !found {
		t.Fatalf("Cursor after the first ingest = found %v, err %v", found, err)
	}
	if err := os.WriteFile(logPath, full, 0o644); err != nil {
		t.Fatalf("restore log: %v", err)
	}
	if _, err := Ingest(context.Background(), src, d, Deps{}); err != nil {
		t.Fatalf("second Ingest: %v", err)
	}
	b, err := src.Bind()
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	row, ok, err := d.Binding(b.Name)
	if err != nil || !ok {
		t.Fatalf("Binding(%s) = found %v, err %v", b.Name, ok, err)
	}
	want, err := d.Rounds(row.ID)
	if err != nil {
		t.Fatalf("Rounds: %v", err)
	}
	wantStats, err := d.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}

	if err := d.SaveCursor(older); err != nil {
		t.Fatalf("restore the older cursor: %v", err)
	}
	if _, err := Ingest(context.Background(), src, d, Deps{}); err != nil {
		t.Fatalf("Ingest from the older cursor: %v", err)
	}
	got, err := d.Rounds(row.ID)
	if err != nil {
		t.Fatalf("Rounds: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rounds after a replay from an older cursor:\n got %+v\nwant %+v", got, want)
	}
	gotStats, err := d.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	for tbl, n := range wantStats.Rows {
		if gotStats.Rows[tbl] != n {
			t.Errorf("Rows[%s] = %d after a replay, want %d", tbl, gotStats.Rows[tbl], n)
		}
	}
}

// A binding re-ingested with nothing appended -- every daemon start re-ingests
// each live binding -- must rebuild its rounds from the events already in,
// not from the empty read: a round rebuilt from no events loses its start,
// its close, its outcome and its cost.
func TestIngestWithNothingNewKeepsEveryRound(t *testing.T) {
	d := openStores(t)
	src := DirSource(copyFixture(t))
	if _, err := Ingest(context.Background(), src, d, Deps{}); err != nil {
		t.Fatalf("first Ingest: %v", err)
	}
	b, err := src.Bind()
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	row, ok, err := d.Binding(b.Name)
	if err != nil || !ok {
		t.Fatalf("Binding(%s) = found %v, err %v", b.Name, ok, err)
	}
	want, err := d.Rounds(row.ID)
	if err != nil || len(want) == 0 {
		t.Fatalf("Rounds after the first ingest = %d rounds, err %v; want some", len(want), err)
	}

	if _, err := Ingest(context.Background(), src, d, Deps{}); err != nil {
		t.Fatalf("second Ingest: %v", err)
	}
	got, err := d.Rounds(row.ID)
	if err != nil {
		t.Fatalf("Rounds: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rounds after an ingest with nothing new =\n%+v\nwant\n%+v", got, want)
	}
}
