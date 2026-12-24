package db

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

var relabelCreated = time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)

// seedRelabel adds a binding with the document doc. feature is empty for a binding with
// no label.
func seedRelabel(t *testing.T, d *DB, name string, created time.Time, feature, doc string) string {
	t.Helper()
	b := newTestBinding(name, created)
	b.Feature, b.Doc = feature, doc
	return saveBinding(t, d, b)
}

func recordJSONFor(name string, created time.Time, extra string) string {
	return fmt.Sprintf(`{"name":%q,"created_at":%q%s}`, name, created.Format(time.RFC3339), extra)
}

func relabelOne(id, feature string) RelabelParams {
	return RelabelParams{Entries: []RelabelEntry{{ID: id, Feature: feature, Line: 1}}}
}

func bindingFeature(t *testing.T, d *DB, id string) (feature, origin string) {
	t.Helper()
	got := queryStrings(t, d, `SELECT COALESCE(feature, '<null>') || '|' || machine FROM binding WHERE id = ?`, id)
	if len(got) != 1 {
		t.Fatalf("binding %s rows = %v", id, got)
	}
	feature, origin, _ = strings.Cut(got[0], "|")
	return feature, origin
}

func docOf(t *testing.T, d *DB, id string) (doc, machine string) {
	t.Helper()
	b, ok, err := d.BindingByID(id)
	if err != nil || !ok {
		t.Fatalf("binding %s = %v, %v", id, ok, err)
	}
	return b.Doc, b.Machine
}

func TestRelabelFillsNullFeature(t *testing.T) {
	d := renameDB(t)
	bid := seedRelabel(t, d, "b1", relabelCreated, "", recordJSONFor("b1", relabelCreated, ""))
	c, err := d.Relabel(relabelOne(bid, "alpha"))
	if err != nil {
		t.Fatalf("Relabel: %v", err)
	}
	if c.Requested != 1 || c.Labelled != 1 || c.Unchanged != 0 || c.SkippedLabelled != 0 || c.RecordsRewritten != 1 {
		t.Errorf("counts = %+v, want one binding labelled and one record rewritten", c)
	}
	if f, o := bindingFeature(t, d, bid); f != "alpha" || o != renameOrigin {
		t.Errorf("binding feature=%q origin=%q, want alpha stamped %s", f, o, renameOrigin)
	}
	js, o := docOf(t, d, bid)
	if !strings.Contains(js, `"feature":"alpha"`) || o != renameOrigin {
		t.Errorf("record = %s origin=%q, want the label and the stamp", js, o)
	}
}

func TestRelabelSkipsLabelledBinding(t *testing.T) {
	d := renameDB(t)
	rj := recordJSONFor("b1", relabelCreated, `,"feature":"old"`)
	bid := seedRelabel(t, d, "b1", relabelCreated, "old", rj)
	before := dumpDB(t, d)
	c, err := d.Relabel(relabelOne(bid, "new"))
	if err != nil {
		t.Fatalf("Relabel: %v", err)
	}
	if c.SkippedLabelled != 1 || c.Labelled != 0 || c.RecordsRewritten != 0 {
		t.Errorf("counts = %+v, want the labelled binding skipped", c)
	}
	if f, _ := bindingFeature(t, d, bid); f != "old" {
		t.Errorf("feature = %q, want old", f)
	}
	if js, _ := docOf(t, d, bid); js != rj {
		t.Errorf("record bytes changed: %s", js)
	}
	if dumpDB(t, d) != before {
		t.Errorf("a skipped binding changed the database")
	}
}

func TestRelabelOverwriteReplacesLabel(t *testing.T) {
	d := renameDB(t)
	bid := seedRelabel(t, d, "b1", relabelCreated, "old", recordJSONFor("b1", relabelCreated, `,"feature":"old"`))
	p := relabelOne(bid, "new")
	p.Overwrite = true
	c, err := d.Relabel(p)
	if err != nil {
		t.Fatalf("Relabel: %v", err)
	}
	if c.Labelled != 1 || c.RecordsRewritten != 1 {
		t.Errorf("counts = %+v, want the label replaced", c)
	}
	if f, _ := bindingFeature(t, d, bid); f != "new" {
		t.Errorf("feature = %q, want new", f)
	}
	if js, _ := docOf(t, d, bid); !strings.Contains(js, `"feature":"new"`) || strings.Contains(js, "old") {
		t.Errorf("record = %s, want the new label only", js)
	}
}

func TestRelabelUnchangedWritesNothing(t *testing.T) {
	d := renameDB(t)
	bid := seedRelabel(t, d, "b1", relabelCreated, "", recordJSONFor("b1", relabelCreated, ""))
	p := relabelOne(bid, "alpha")
	p.Overwrite = true
	if _, err := d.Relabel(p); err != nil {
		t.Fatalf("first Relabel: %v", err)
	}
	before := dumpDB(t, d)
	c, err := d.Relabel(p)
	if err != nil {
		t.Fatalf("second Relabel: %v", err)
	}
	if c.Unchanged != 1 || c.Labelled != 0 || c.SkippedLabelled != 0 || c.RecordsRewritten != 0 {
		t.Errorf("counts = %+v, want one unchanged", c)
	}
	if dumpDB(t, d) != before {
		t.Errorf("running the same relabel twice changed the second time")
	}
}

func TestRelabelRefusesUnknownIDWritesNothing(t *testing.T) {
	d := renameDB(t)
	a := seedRelabel(t, d, "a", relabelCreated, "", recordJSONFor("a", relabelCreated, ""))
	b := seedRelabel(t, d, "b", relabelCreated.Add(time.Hour), "", recordJSONFor("b", relabelCreated.Add(time.Hour), ""))
	before := dumpDB(t, d)
	_, err := d.Relabel(RelabelParams{Entries: []RelabelEntry{
		{ID: a, Feature: "x", Line: 1}, {ID: "01NOSUCHID", Feature: "x", Line: 2}, {ID: b, Feature: "x", Line: 3},
	}})
	if !errors.Is(err, ErrRelabelRefused) || !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), "01NOSUCHID") {
		t.Fatalf("err = %v, want a refusal naming line 2 and the id", err)
	}
	if dumpDB(t, d) != before {
		t.Errorf("a refused batch wrote to the valid ids")
	}
}

func TestRelabelRefusesOtherOriginID(t *testing.T) {
	d := renameDB(t)
	bid := seedRelabel(t, d, "b1", relabelCreated, "", recordJSONFor("b1", relabelCreated, ""))
	execRaw(t, d, `UPDATE binding SET machine = '01OTHER' WHERE id = ?`, bid)
	before := dumpDB(t, d)
	_, err := d.Relabel(relabelOne(bid, "x"))
	if !errors.Is(err, ErrRelabelRefused) || !strings.Contains(err.Error(), "01OTHER") {
		t.Fatalf("err = %v, want a refusal naming the other origin", err)
	}
	if dumpDB(t, d) != before {
		t.Errorf("a refused batch wrote")
	}
}

func TestRelabelRewritesRecordJSONBytePreserving(t *testing.T) {
	d := renameDB(t)
	rj := `{"name":"b1","big":9007199254740993,"created_at":"2026-09-01T10:00:00Z","unknown":{"a":1.50,"h":"<&>"},"feature":"old","tail":[1,2]}`
	bid := seedRelabel(t, d, "b1", relabelCreated, "", rj)
	if _, err := d.Relabel(relabelOne(bid, "new")); err != nil {
		t.Fatalf("Relabel: %v", err)
	}
	want := strings.Replace(rj, `"feature":"old"`, `"feature":"new"`, 1)
	if js, _ := docOf(t, d, bid); js != want {
		t.Errorf("record = %s\nwant     %s", js, want)
	}
}

func TestRelabelAppendsMissingFeatureKey(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"non-empty": {`{"a":1}`, `{"a":1,"feature":"x"}`},
		"empty":     {`{}`, `{"feature":"x"}`},
	} {
		t.Run(name, func(t *testing.T) {
			if got := relabelDoc([]byte(tc.in), nil, ptr("x"), nil); string(got) != tc.want {
				t.Errorf("relabelDoc(%s) = %s; want %s", tc.in, got, tc.want)
			}
		})
	}
	if got := relabelDoc([]byte(`[1]`), nil, ptr("x"), nil); string(got) != `[1]` {
		t.Errorf("a non-object was rewritten: %s", got)
	}
}

func TestRelabelRewritesOnlyTheNamedBindingsRecord(t *testing.T) {
	d := renameDB(t)
	oldCreated, newCreated := relabelCreated, relabelCreated.Add(48*time.Hour)
	oldID := seedRelabel(t, d, "reused", oldCreated, "", recordJSONFor("reused", oldCreated, ""))
	inTx(t, d, func(tx *Tx) error { return tx.BindingRemove(oldID, oldCreated.Add(time.Hour)) })
	// The name is free again once the first binding is off the live list.
	newDoc := recordJSONFor("reused", newCreated, "")
	newID := seedRelabel(t, d, "reused", newCreated, "", newDoc)
	if _, err := d.Relabel(relabelOne(oldID, "alpha")); err != nil {
		t.Fatalf("Relabel: %v", err)
	}
	if js, _ := docOf(t, d, oldID); !strings.Contains(js, `"feature":"alpha"`) {
		t.Errorf("removed binding = %s, want the label", js)
	}
	if js, _ := docOf(t, d, newID); js != newDoc {
		t.Errorf("live binding of the reused name changed: %s", js)
	}
	if f, _ := bindingFeature(t, d, newID); f != "<null>" {
		t.Errorf("new binding feature = %q, want untouched", f)
	}
}

// TestLabelChangeMovesAllRounds pins that a label is the whole binding's: every round
// it has carries the new one, and another binding's rounds keep theirs.
func TestLabelChangeMovesAllRounds(t *testing.T) {
	d := renameDB(t)
	bid := seedRelabel(t, d, "b1", relabelCreated, "old", `{"feature":"old"}`)
	other := seedRelabel(t, d, "b2", relabelCreated, "old", `{"feature":"old"}`)
	for _, id := range []string{bid, other} {
		saveRounds(t, d, newTestRound(id, 1, OutcomeReported), newTestRound(id, 2, OutcomeReported), newTestRound(id, 3, OutcomeOpen))
	}
	inTx(t, d, func(tx *Tx) error {
		return tx.BindingRelabel(bid, ptr("p_new"), ptr("https://example.test/new"), ptr("new"), ptr("ABC-7"))
	})

	const labels = `SELECT number || ' ' || COALESCE(project, '') || ' ' || COALESCE(project_url, '') || ' ' || COALESCE(feature, '') || ' ' || COALESCE(ticket, '')
		FROM round WHERE binding_id = ? ORDER BY number`
	for id, want := range map[string]string{bid: "p_new https://example.test/new new ABC-7", other: "  old "} {
		for i, got := range queryStrings(t, d, labels, id) {
			if got != fmt.Sprintf("%d %s", i+1, want) {
				t.Errorf("round of %s = %q, want labels %q", id, got, want)
			}
		}
	}
	rows, err := d.Query(Filter{Feature: "new"})
	if err != nil || len(rows) != 3 {
		t.Errorf("rounds with the new label = %d, %v, want 3", len(rows), err)
	}
}

func TestRelabelDryRunWritesNothing(t *testing.T) {
	d := renameDB(t)
	a := seedRelabel(t, d, "a", relabelCreated, "", recordJSONFor("a", relabelCreated, ""))
	b := seedRelabel(t, d, "b", relabelCreated.Add(time.Hour), "keep", recordJSONFor("b", relabelCreated.Add(time.Hour), ""))
	before := dumpDB(t, d)
	p := RelabelParams{DryRun: true, Entries: []RelabelEntry{{ID: a, Feature: "x", Line: 1}, {ID: b, Feature: "y", Line: 2}}}
	c, err := d.Relabel(p)
	if err != nil {
		t.Fatalf("Relabel: %v", err)
	}
	if !c.DryRun || c.Labelled != 1 || c.SkippedLabelled != 1 || c.RecordsRewritten != 1 || len(c.Changes) != 1 {
		t.Errorf("dry-run counts = %+v, want the counts an apply would produce", c)
	}
	if dumpDB(t, d) != before {
		t.Errorf("a dry run changed a table")
	}
	p.DryRun = false
	applied, err := d.Relabel(p)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	c.DryRun = false
	if applied.Labelled != c.Labelled || applied.SkippedLabelled != c.SkippedLabelled || applied.RecordsRewritten != c.RecordsRewritten {
		t.Errorf("apply counts = %+v, dry-run counts = %+v", applied, c)
	}
}
