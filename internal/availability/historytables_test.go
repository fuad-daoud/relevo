package availability

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// The row half of the histories: what each append point writes. Every case here writes
// through a real append point rather than through the helper, so what is pinned is the
// wiring the production paths take.

// withHistory is d with the stores it records into, so a case can read the rows back
// by hand the way a peer would find them.
func withHistory(t *testing.T, d Deps) (Deps, *db.DB) {
	t.Helper()
	return d, d.History
}

// itoa is a millisecond timestamp as the assertions below want it written.
func itoa(ms int64) string { return strconv.FormatInt(ms, 10) }

// eventRows reads every usage_limit_event row as "kind provider machine at_ms",
// so a case says what was written rather than only how many rows.
func eventRows(t *testing.T, d *db.DB) []string {
	t.Helper()
	raw, err := db.OpenRaw(db.SharedPath(d.Dir()))
	if err != nil {
		t.Fatalf("open the file for reading: %v", err)
	}
	defer func() { _ = raw.Close() }()

	rows, err := raw.Query(`SELECT kind, provider, machine, at_ms FROM usage_limit_event ORDER BY at_ms, id`)
	if err != nil {
		t.Fatalf("read usage_limit_event: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var kind, provider, machine string
		var atMS int64
		if err := rows.Scan(&kind, &provider, &machine, &atMS); err != nil {
			t.Fatalf("read usage_limit_event: %v", err)
		}
		out = append(out, kind+" "+provider+" "+machine+" "+itoa(atMS))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read usage_limit_event: %v", err)
	}
	return out
}

// sampleRows reads every latency_sample row as "token machine at_ms".
func sampleRows(t *testing.T, d *db.DB) []string {
	t.Helper()
	raw, err := db.OpenRaw(db.PrivatePath(d.Dir()))
	if err != nil {
		t.Fatalf("open the file for reading: %v", err)
	}
	defer func() { _ = raw.Close() }()

	rows, err := raw.Query(`SELECT token, machine, at_ms FROM latency_sample ORDER BY at_ms, id`)
	if err != nil {
		t.Fatalf("read latency_sample: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var token, machine string
		var atMS int64
		if err := rows.Scan(&token, &machine, &atMS); err != nil {
			t.Fatalf("read latency_sample: %v", err)
		}
		out = append(out, token+" "+machine+" "+itoa(atMS))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read latency_sample: %v", err)
	}
	return out
}

// A gate writes one row of its own, under its own installation, with the
// observation's fields, and the reader sees it there rather than in a document.
func TestAppendEntryLockedWritesOneEventRow(t *testing.T) {
	t.Parallel()
	d, shared := withHistory(t, testDeps(t))

	if _, err := Unavailable(d, testClaudeRef, time.Time{}, "5h window"); err != nil {
		t.Fatalf("Unavailable: %v", err)
	}

	want := "rate_limited test m1 " + itoa(db.UnixMS(baseTime))
	got := eventRows(t, shared)
	if len(got) != 1 || got[0] != want {
		t.Fatalf("usage_limit_event rows = %v, want [%q]", got, want)
	}
	if h := readHistory(t, d); len(h.Events) != 1 {
		t.Fatalf("got %d history events, want the row the gate wrote", len(h.Events))
	}
}

// A clear that removed something records one row of its own, carrying the kind
// only a clear has and the oldest removal it removed.
func TestAvailableClearWritesOneEventRow(t *testing.T) {
	t.Parallel()
	d, shared := withHistory(t, testDeps(t))

	if _, err := Unavailable(d, testClaudeRef, time.Time{}, "5h window"); err != nil {
		t.Fatalf("Unavailable: %v", err)
	}
	cleared := baseTime.Add(time.Millisecond) // rows of one time are read in any order
	d.Now = func() time.Time { return cleared }
	if _, removed, err := Available(d, "test", ClearedByMasterMind); err != nil || removed == 0 {
		t.Fatalf("Available = (%d, %v), want the gate cleared", removed, err)
	}

	got := eventRows(t, shared)
	// One row for the rate limit and one for the clear, both this machine's.
	if len(got) != 2 {
		t.Fatalf("usage_limit_event rows = %v, want the gate and the clear", got)
	}
	if got[1] != "cleared test m1 "+itoa(db.UnixMS(cleared)) {
		t.Fatalf("the clear's row = %q, want a cleared event under this machine's origin", got[1])
	}
}

// A probe writes one row of its own, with the figure the sample carries.
func TestProbeRecordsOneSampleRow(t *testing.T) {
	t.Parallel()
	d, shared := withHistory(t, testDeps(t))

	recordLatency(d, ProbeResult{
		Sample: Sample{At: baseTime, Token: testClaudeRef, Host: "laptop", TTFTMS: 120, TotalMS: 900},
		Name:   "claude",
	})

	want := testClaudeRef + " m1 " + itoa(db.UnixMS(baseTime))
	got := sampleRows(t, shared)
	if len(got) != 1 || got[0] != want {
		t.Fatalf("latency_sample rows = %v, want [%q]", got, want)
	}
	if h, err := LoadLatency(d); err != nil || len(h.Samples) != 1 {
		t.Fatalf("latency history = %+v (%v), want the row the probe wrote", h, err)
	}
}

// TestAReadShowsTheWindowOfAKeptHistory pins that the rows before the window are kept
// and not shown, for every machine's rows.
func TestAReadShowsTheWindowOfAKeptHistory(t *testing.T) {
	t.Parallel()
	d, shared := withHistory(t, testDeps(t))

	addEvents(t, d,
		Event{At: baseTime.Add(-400 * 24 * time.Hour), Kind: RateLimited, Provider: "years"},
		Event{At: baseTime.Add(-HistoryShownWindow - time.Second), Kind: SpawnFailed, Provider: "aged"},
		Event{At: baseTime.Add(-HistoryShownWindow), Kind: SpawnFailed, Provider: "edge"},
		Event{At: baseTime.Add(-time.Hour), Kind: RateLimited, Provider: "live"},
	)
	for _, at := range []time.Time{baseTime.Add(-LatencyShownWindow - time.Second), baseTime.Add(-time.Hour)} {
		if err := recordSample(d, Sample{At: at, Token: testClaudeRef, TTFTMS: 1, TotalMS: 2}); err != nil {
			t.Fatalf("recordSample: %v", err)
		}
	}

	var shown []string
	for _, e := range readHistory(t, d).Events {
		shown = append(shown, e.Provider)
	}
	if !slices.Equal(shown, []string{"edge", "live"}) {
		t.Errorf("shown = %v, want what is inside the window", shown)
	}
	if h, err := LoadLatency(d); err != nil || len(h.Samples) != 1 {
		t.Errorf("samples shown = %+v, %v, want the one inside the window", h.Samples, err)
	}
	if all, err := shared.LimitEvents(0); err != nil || len(all) != 4 {
		t.Errorf("rows = %d, %v, want all 4 kept", len(all), err)
	}
	if got := sampleRows(t, shared); len(got) != 2 {
		t.Errorf("sample rows = %v, want both kept", got)
	}
}

// A Deps with no stores reads an empty history and records no sample: a
// machine with no database keeps no history at all.
func TestHistoryRowsAreOptional(t *testing.T) {
	t.Parallel()
	d := testDeps(t)
	d.History = nil

	if _, err := Unavailable(d, testClaudeRef, time.Time{}, "5h window"); err != nil {
		t.Fatalf("Unavailable: %v", err)
	}
	recordLatency(d, ProbeResult{Sample: Sample{At: baseTime, Token: testClaudeRef}, Name: "claude"})
	if h := readHistory(t, d); len(h.Events) != 0 {
		t.Fatalf("got %d history events, want none from a machine with no stores", len(h.Events))
	}
	if h, err := LoadLatency(d); err != nil || len(h.Samples) != 0 {
		t.Fatalf("latency history = %+v (%v), want none from a machine with no stores", h, err)
	}
}
