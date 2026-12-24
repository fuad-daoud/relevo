package convert

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
)

const (
	limitsDocument = `{"events":[
		{"at":"2026-10-02T10:00:00.123456789Z","kind":"gate","provider":"openai","account":"a","token":"t","source":"user","binding":"api","note":"resets at 5","since":"2026-10-02T09:00:00Z"},
		{"at":"2026-10-01T12:00:00+02:00","kind":"clear","provider":"anthropic","source":"auto"}]}`
	latencyDocument = `{"samples":[{"at":"2026-10-01T10:00:00Z","token":"t","host":"h","ttft_ms":120,"total_ms":900,"err":"slow"}]}`
)

func kvRow(key, value string) oldfixture.Row {
	return oldfixture.Row{Table: "kv", Values: fields{"key": key, "value_json": value}}
}

// Where the daemon never ran, limits and latency are still one document each.
// Their entries come out as the rows v0.27.3 would have made of them.
func TestDocumentsBecomeRows(t *testing.T) {
	r := build(t, oldfixture.Spec{
		Shared: []oldfixture.Row{kvRow("latency", latencyDocument)},
		Local:  []oldfixture.Row{kvRow("availability", limitsDocument), kvRow("serve.latency", strings.Replace(latencyDocument, `"h"`, `"served"`, 1))},
	})
	limits, count := rowsOf(t, r, "availability_event")
	if len(limits) != 2 || count.Documents != 2 || count.Shared+count.Local != 0 {
		t.Fatalf("%d limits from %+v", len(limits), count)
	}
	for col, want := range map[string]any{"at_ms": time.Date(2026, 10, 2, 10, 0, 0, 123e6, time.UTC).UnixMilli(), "kind": "gate", "provider": "openai",
		"account": "a", "token": "t", "source": "user", "binding": "api", "note": "resets at 5",
		"since_ms": time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC).UnixMilli(), "origin": oldfixture.Self} {
		if got := limits[1].cell(col); got != want {
			t.Errorf("%s = %v, want %v", col, got, want)
		}
	}
	if limits[0].cell("kind") != "clear" || limits[0].cell("since_ms") != nil {
		t.Errorf("the older entry = %v, want it first and with no start", limits[0].cells)
	}

	samples, count := rowsOf(t, r, "latency_sample")
	if len(samples) != 2 || count.Documents != 2 || samples[0].cell("host") != "h" || samples[1].cell("host") != "served" ||
		samples[0].cell("ttft_ms") != int64(120) || samples[0].cell("total_ms") != int64(900) || samples[0].cell("err") != "slow" {
		t.Errorf("samples = %v, %+v", samples, count)
	}
}

// The old version reads a document where it reads every kv row: in the local
// file first. One in the other file is left over.
func TestTheLocalDocumentIsTheOneInUse(t *testing.T) {
	r := build(t, oldfixture.Spec{
		Shared: []oldfixture.Row{kvRow("latency", strings.Replace(latencyDocument, `"h"`, `"left over"`, 1))},
		Local:  []oldfixture.Row{kvRow("latency", latencyDocument)},
	})
	samples, _ := rowsOf(t, r, "latency_sample")
	if len(samples) != 1 || samples[0].cell("host") != "h" {
		t.Errorf("samples = %v, want the local file's one", samples)
	}
	// The other is not dropped in silence.
	if _, count := rowsOf(t, r, "kv"); len(count.Repeats) != 1 || !count.Repeats[0].Differs {
		t.Errorf("repeats = %+v, want the shared file's document", count.Repeats)
	}
}

// The id is the one v0.27.3 makes, so a move it had begun is recognised. The
// text hashed is spelled out, as any change of a field would change every id.
func TestDocumentRowID(t *testing.T) {
	at := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	got, err := documentRowID("origin", "latency_sample", at, latencyEntry{At: at, Token: "t", Host: "h", TTFTMS: 1, TotalMS: 2})
	if err != nil {
		t.Fatal(err)
	}
	if want := ulidOf(at, `originlatency_sample{"at":"2026-10-01T10:00:00Z","token":"t","host":"h","ttft_ms":1,"total_ms":2}`); got != want {
		t.Errorf("latency id = %s, want %s", got, want)
	}
	got, err = documentRowID("origin", "availability_event", at, availabilityEntry{At: at, Kind: "gate", Provider: "p", Source: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if want := ulidOf(at, `originavailability_event{"at":"2026-10-01T10:00:00Z","kind":"gate","provider":"p","source":"user"}`); got != want {
		t.Errorf("limits id = %s, want %s", got, want)
	}
	if _, err := documentRowID("o", "t", at, func() {}); err == nil {
		t.Error("an entry that cannot be encoded got an id")
	}
}

// A move that was killed wrote rows and kept the document. Each entry is then
// handed out once, and so is one the document itself holds twice.
func TestAMovedDocumentEntryIsARepeat(t *testing.T) {
	rows, _ := rowsOf(t, build(t, oldfixture.Spec{Shared: []oldfixture.Row{kvRow("availability", limitsDocument)}}), "availability_event")
	moved := fields{}
	for _, col := range rows[0].table.cols {
		moved[col] = rows[0].cell(col)
	}
	twice := strings.Replace(limitsDocument, `[`, `[{"at":"2026-10-02T10:00:00.123456789Z","kind":"gate","provider":"openai","account":"a","token":"t","source":"user","binding":"api","note":"resets at 5","since":"2026-10-02T09:00:00Z"},`, 1)
	got, count := rowsOf(t, build(t, oldfixture.Spec{
		Shared: []oldfixture.Row{{Table: "availability_event", Values: moved}},
		Local:  []oldfixture.Row{kvRow("availability", twice)},
	}), "availability_event")
	if len(got) != 2 || count.Documents != 3 || count.Shared != 1 || len(count.Repeats) != 2 {
		t.Errorf("%d rows from %+v, want 2 from 1 row, 3 entries and 2 repeats", len(got), count)
	}
}

func TestADocumentThatCannotBeReadIsAnError(t *testing.T) {
	for _, tc := range []struct{ table, key, value string }{
		{"availability_event", "availability", `{"events":[{"at":"2026-10-01T10:00:00Z","mood":"new"}]}`},
		{"availability_event", "serve.availability", `[`},
		{"latency_sample", "latency", `{"samples":[{"at":"yesterday"}]}`},
		{"latency_sample", "latency", latencyDocument + `{}`},
	} {
		r := build(t, oldfixture.Spec{Shared: []oldfixture.Row{kvRow(tc.key, tc.value)}})
		_, err := r.each(context.Background(), tc.table, func(oldRow) error { return nil })
		if !errors.Is(err, errOldValue) || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("%s: err = %v, want %v naming %s", tc.value, err, errOldValue, tc.key)
		}
	}
}
