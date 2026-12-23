package convert

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
)

// mostHeld runs do and returns by how much more was reachable at most as another log was
// read. It is measured at places of the program and after a collection each time, so it
// does not depend on how much garbage a busy machine lets pile up.
func mostHeld(t *testing.T, do func()) (most, looks int) {
	t.Helper()
	live := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	reachable := func() int {
		runtime.GC()
		metrics.Read(live)
		return int(live[0].Value.Uint64())
	}
	was := beforeALog
	defer func() { beforeALog = was }()
	before, logs := reachable(), 0
	beforeALog = func() {
		// Every one would only take longer: what is held of all logs grows from one to the next.
		if logs++; logs%5 == 0 {
			most = max(most, reachable()-before)
			looks++
		}
	}
	do()
	return most, looks
}

// The logs of a busy server are larger than the memory a small one has, so neither half
// may hold them all.
func TestTheLogsAreNotHeldAtOnce(t *testing.T) {
	const bindings, entry = 80, 50 << 10
	says := strings.Repeat("a long word ", entry/12)
	var spec oldfixture.Spec
	total := 0
	for i := range bindings {
		b := oldfixture.Binding{Name: fmt.Sprint("b", i), Machine: oldfixture.Self, Created: oldfixture.Start, RecordID: fmt.Sprint("rec-", i), HistoryID: fmt.Sprint("his-", i),
			Rounds: []int{1}, Events: oldfixture.Log(1)}
		for j := range b.Events {
			b.Events[j].JSON = fmt.Sprintf(`{"round":1,"kind":%q,"payload":%q}`, b.Events[j].Kind, says)
			total += 2 * len(b.Events[j].JSON) // the record's log has it, and the history's
		}
		if i%10 == 0 {
			b.RecordID = "" // the history alone knows it
		}
		spec.Shared = append(spec.Shared, b.Rows(t)...)
	}
	root := fixture(t, spec)
	spec = oldfixture.Spec{} // it holds the same texts
	most, looks := mostHeld(t, func() { mustConvert(t, root) })
	t.Logf("held %d kB for logs of %d kB, after %d looks", most>>10, total>>10, looks)
	if most > total/4 {
		t.Errorf("it held %d kB for logs of %d kB", most>>10, total>>10)
	}
	// Each half reads both logs of a binding once at least.
	if looks < 2*2*bindings/5 {
		t.Errorf("looked %d times, which is not all through both halves", looks)
	}
}

// A row that is read again is the one that was handed out, from whichever file that was.
func TestALightRowIsReadAgainFromItsOwnFile(t *testing.T) {
	s := oldfixture.Zen(t)
	for table, values := range map[string]fields{
		"event":         {"id": "his-api-e0", "binding_id": "his-api", "seq": 0, "entry_json": `{"of":"the other file"}`},
		"binding_event": {"record_id": "rec-api", "seq": 1, "round": 1, "entry_json": `{"of":"the other file"}`},
	} {
		s.Local = append(s.Local, row(table, values), row(table, fields{"id": "more", "binding_id": "his-api", "record_id": "rec-api", "seq": 90, "round": 1,
			"entry_json": `{"of":"the local file alone"}`, "ts": later(0)}))
	}
	for i := range s.Local {
		if table, _ := oldTableNamed(s.Local[i].Table); table.name == "event" || table.name == "binding_event" {
			maps.DeleteFunc(s.Local[i].Values, func(col string, _ any) bool { return table.index(col) < 0 })
		}
	}
	r := build(t, s)
	for _, table := range []string{"event", "binding_event"} {
		rows, _ := rowsOf(t, r, table)
		var light []oldRow
		files := map[*oldFile]int{}
		for _, row := range rows {
			light = append(light, row.light())
			files[row.file]++
		}
		again, err := whole(context.Background(), light)
		if err != nil || !reflect.DeepEqual(again, rows) || len(files) != 2 {
			t.Errorf("%s: %v, from %v:\n got %v\nwant %v", table, err, files, again, rows)
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: a light row said what it was read without", table)
				}
			}()
			light[0].cell("entry_json")
		}()
	}
}

// An entry that is not there any more stops both halves. Taken for an empty one it would
// be lost, or pass for equal.
func TestAnEntryThatCannotBeReadAgainIsAnError(t *testing.T) {
	ctx := context.Background()
	old, err := build(t, oldfixture.Zen(t)).bindings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	record, history := &old.Records[0], &old.Histories[0]
	gone := func(events []oldEvent) oldRow {
		events[0].Row.rowid = -1
		return events[0].Row
	}
	live, copied := gone(record.Events), gone(history.Events)
	s := &subject{id: "s", record: &record.Row, history: &history.Row}
	id := history.ID
	c := &comparer{old: &oldReader{}, looked: map[string]bool{}}
	_, errRecord := matched{Record: record}.wholeLogs(ctx)
	_, errHistory := matched{History: history}.wholeLogs(ctx)
	for name, err := range map[string]error{
		"the record's":            errRecord,
		"the history's":           errHistory,
		"to pair them":            c.checkPairs(ctx, []*subject{s}, logs{}, logs{id: {copied}}),
		"to say they are one":     c.checkPairs(ctx, []*subject{{id: "r", record: &record.Row}, {id: id, history: &history.Row}}, logs{}, logs{id: {copied}}),
		"to compare the live one": c.compareEvents(ctx, []*subject{s}, logs{"s": {live}}, logs{}),
		"to compare the history":  c.compareEvents(ctx, []*subject{s}, logs{}, logs{id: {copied}}),
	} {
		if !errors.Is(err, sql.ErrNoRows) || !strings.Contains(err.Error(), "event [") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := whole(ctx, []oldRow{{table: live.table, cells: live.cells, file: closedFile(t)}}); err == nil {
		t.Error("a row was read from a closed file")
	}
}

func closedFile(t *testing.T) *oldFile {
	t.Helper()
	r := build(t, oldfixture.Spec{})
	_ = r.shared.pool.Close()
	return r.shared
}
