package dbtest

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
)

// What two machines that have each other's lists must have the same of.

// SharedRows returns every shared row that travels, one line each, so that two machines that
// know the same have the same lines. A column that is about one machine, or only says when a
// row was written, is left out; the place of an item in its list is its rank there.
func SharedRows(t testing.TB, d *db.DB) []string {
	t.Helper()
	raw, err := db.OpenRaw(db.SharedPath(d.Dir()))
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	defer func() { _ = raw.Close() }() // it was only read
	w := &teller{raw: raw}
	var out []string
	for _, table := range slices.Sorted(maps.Keys(ToldColumns)) {
		columns := ToldColumns[table]
		if columns == nil {
			continue
		}
		where := `1`
		if _, ok := columns["owner"]; ok {
			where = `owner = ''`
		}
		rows := w.rows(table, where)
		if table == "setting" {
			rank(rows)
		}
		for _, r := range rows {
			out = append(out, w.line(table, r))
		}
	}
	if w.err != nil {
		t.Fatalf("SharedRows: %v", w.err)
	}
	slices.Sort(out)
	return out
}

// rank replaces the position of each item by its place among the items of its list.
func rank(settings []map[string]any) {
	slices.SortFunc(settings, func(a, b map[string]any) int { return cmp.Compare(number(a["position"]), number(b["position"])) })
	places := map[string]int64{}
	for _, r := range settings {
		sec, _, _ := strings.Cut(text(r["key"]), "/")
		r["position"] = nil
		if (sec == "candidates" || sec == "accounts") && number(r["removed"]) == 0 {
			places[sec]++
			r["position"] = places[sec]
		}
	}
}

func (w *teller) line(table string, row map[string]any) string {
	var b strings.Builder
	b.WriteString(table)
	for _, c := range slices.Sorted(maps.Keys(row)) {
		if path := ToldColumns[table][c]; path == untoldLocal || path == untoldTime {
			continue
		}
		is := row[c]
		if s, ok := is.(string); ok && remoteColumns[c] {
			is = toldRemote(s)
		}
		if is = w.plain(is); is != "" {
			fmt.Fprintf(&b, " %s=%v", c, is)
		}
	}
	return b.String()
}

// Miscopied returns what the rows of other machines say that is not what the last entry of
// those machines said. It is for a moment at which nothing of theirs is on its way.
func Miscopied(t testing.TB, d *db.DB) []string {
	t.Helper()
	raw, err := db.OpenRaw(db.SharedPath(d.Dir()))
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	defer func() { _ = raw.Close() }() // it was only read
	all, err := said(d)
	if err != nil {
		t.Fatalf("the lists here: %v", err)
	}
	beyondTheEnd(t, raw, d, all)
	delete(all, d.Machine())
	var out []string
	for machine, list := range all {
		wrong, err := compare(raw, machine, list, true)
		if err != nil {
			t.Fatalf("the rows of %s: %v", machine, err)
		}
		out = append(out, wrong...)
	}
	return out
}

// beyondTheEnd adds what is here of a removed machine's list after its end. It is not read as a
// part of that list any more, as it is passed on to nobody, but the rows say it.
func beyondTheEnd(t testing.TB, raw queryer, d *db.DB, all map[string][]entry.Entry) {
	t.Helper()
	rows, err := raw.Query(`SELECT DISTINCT e.kind, e.key FROM entry e JOIN list l ON l.id = e.list WHERE e.number > l.ends_at`)
	if err != nil {
		t.Fatalf("entries after an end: %v", err)
	}
	defer func() { _ = rows.Close() }() // what it read is checked below
	for rows.Next() {
		var kind, key string
		if err := rows.Scan(&kind, &key); err != nil {
			t.Fatalf("entries after an end: %v", err)
		}
		made, err := d.EntriesOf(entry.Kind(kind), key)
		if err != nil {
			t.Fatalf("entries after an end: %v", err)
		}
		for _, e := range made {
			all[e.Machine] = append(all[e.Machine], e.Entry)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("entries after an end: %v", err)
	}
}
