package availability

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/db"
)

func TestExpired(t *testing.T) {
	now := time.Date(2026, 9, 11, 15, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		until time.Time
		want  bool
	}{
		{"zero Until", time.Time{}, false},
		{"Until in future", now.Add(time.Minute), false},
		{"Until equals now", now, true},
		{"Until in past", now.Add(-time.Minute), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := Entry{Until: tt.until}
			if got := e.Expired(now); got != tt.want {
				t.Errorf("Expired(%v) with Until %v = %v, want %v", now, tt.until, got, tt.want)
			}
		})
	}
}

func TestPruneAppendClearArePure(t *testing.T) {
	now := time.Date(2026, 9, 11, 15, 0, 0, 0, time.UTC)
	e1 := Entry{
		Kind:    SpawnFailed,
		Subject: "claude/anthropic/sonnet",
		At:      now.Add(-2 * time.Hour),
		Until:   now.Add(time.Hour),
		Source:  "relevo",
	}
	e2 := Entry{
		Kind:    RateLimited,
		Subject: "anthropic",
		At:      now.Add(-2 * time.Hour),
		Until:   now.Add(-time.Hour),
		Source:  "planner",
	}
	e3 := Entry{
		Kind:    SpawnFailed,
		Subject: "opencode/openrouter/deepseek",
		At:      now.Add(-time.Hour),
		Source:  "relevo",
	}

	origEntries := []Entry{e1, e2, e3}
	l := Ledger{Entries: origEntries}
	origCopy := append([]Entry(nil), origEntries...)

	// Prune drops expired entry e2
	pruned := l.Prune(now)
	if !reflect.DeepEqual(l.Entries, origCopy) {
		t.Fatalf("Prune mutated receiver entries: got %v, want %v", l.Entries, origCopy)
	}
	wantPruned := []Entry{e1, e3}
	if !reflect.DeepEqual(pruned.Entries, wantPruned) {
		t.Errorf("Prune() = %v, want %v", pruned.Entries, wantPruned)
	}

	// Append adds e4 at the end without mutating original
	e4 := Entry{
		Kind:    RateLimited,
		Subject: "google",
		At:      now,
		Source:  "planner",
	}
	appended := l.Append(e4)
	if !reflect.DeepEqual(l.Entries, origCopy) {
		t.Fatalf("Append mutated receiver entries: got %v, want %v", l.Entries, origCopy)
	}
	wantAppended := []Entry{e1, e2, e3, e4}
	if !reflect.DeepEqual(appended.Entries, wantAppended) {
		t.Errorf("Append() = %v, want %v", appended.Entries, wantAppended)
	}

	// Clear removes e1 matching SpawnFailed and subject
	cleared := l.Clear(SpawnFailed, "claude/anthropic/sonnet")
	if !reflect.DeepEqual(l.Entries, origCopy) {
		t.Fatalf("Clear mutated receiver entries: got %v, want %v", l.Entries, origCopy)
	}
	wantCleared := []Entry{e2, e3}
	if !reflect.DeepEqual(cleared.Entries, wantCleared) {
		t.Errorf("Clear() = %v, want %v", cleared.Entries, wantCleared)
	}
}

func TestClearMatchesKindAndSubject(t *testing.T) {
	e1 := Entry{Kind: RateLimited, Subject: "anthropic"}
	e2 := Entry{Kind: RateLimited, Subject: "google"}
	e3 := Entry{Kind: SpawnFailed, Subject: "anthropic"}

	l := Ledger{Entries: []Entry{e1, e2, e3}}
	got := l.Clear(RateLimited, "anthropic")

	want := []Entry{e2, e3}
	if !reflect.DeepEqual(got.Entries, want) {
		t.Errorf("Clear(RateLimited, anthropic) = %v, want %v", got.Entries, want)
	}
}

func TestLoadLedgerMissingIsEmpty(t *testing.T) {
	for name, g := range map[string]GateStore{"no store": nil, "an empty store": MachineGates(testStores(t))} {
		l, err := LoadLedger(g)
		if err != nil {
			t.Fatalf("%s: LoadLedger() unexpected error: %v", name, err)
		}
		if len(l.Entries) != 0 {
			t.Errorf("%s: LoadLedger() got %d entries, want 0", name, len(l.Entries))
		}
	}
}

func TestRecordLoadLedgerRoundTrip(t *testing.T) {
	g := MachineGates(testStores(t))
	tz := time.FixedZone("EST", -5*3600)
	orig := Ledger{
		Entries: []Entry{
			{
				Kind:    SpawnFailed,
				Subject: "claude/anthropic/sonnet",
				At:      time.Date(2026, 9, 11, 14, 0, 0, 0, tz),
				Until:   time.Date(2026, 9, 11, 14, 10, 0, 0, tz),
				Note:    "exit 1",
				Source:  "relevo",
				Binding: "cand-a",
			},
			{
				Kind:    RateLimited,
				Subject: "anthropic",
				At:      time.Date(2026, 9, 11, 15, 0, 0, 0, tz),
				Until:   time.Time{},
				Note:    "5-hour window hit",
				Source:  "planner",
				Binding: "cand-b",
			},
		},
	}

	if err := g.Record(orig.Entries...); err != nil {
		t.Fatalf("Record failed: %v", err)
	}

	loaded, err := LoadLedger(g)
	if err != nil {
		t.Fatalf("LoadLedger failed: %v", err)
	}

	norm := func(l Ledger) Ledger {
		entries := make([]Entry, len(l.Entries))
		for i, e := range l.Entries {
			e.At = e.At.UTC()
			if !e.Until.IsZero() {
				e.Until = e.Until.UTC()
			}
			entries[i] = e
		}
		return Ledger{Entries: entries}
	}

	if !reflect.DeepEqual(norm(orig), norm(loaded)) {
		t.Errorf("round-trip mismatch:\ngot:  %+v\nwant: %+v", norm(loaded), norm(orig))
	}
}

// TestLedgerKeepsTheOrderOfTheEdits pins the order a ledger reads in, whatever rows and
// files its entries are in: by time, and entries of one time as they were recorded.
func TestLedgerKeepsTheOrderOfTheEdits(t *testing.T) {
	g := MachineGates(testStores(t))
	var want []string
	for _, e := range []Entry{
		{Kind: RateLimited, Subject: "z", At: baseTime, Note: "1"},
		{Kind: RateLimited, Subject: "a", At: baseTime, Note: "2"},
		{Kind: SpawnFailed, Subject: testAgyRef, At: baseTime.Add(time.Minute), Note: "3"},
		{Kind: RateLimited, Subject: "a", At: baseTime.Add(2 * time.Minute), Note: "4"},
	} {
		e.Source = "relevo"
		want = append(want, e.Note)
		if err := g.Record(e); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	l, err := LoadLedger(g)
	if err != nil {
		t.Fatalf("LoadLedger: %v", err)
	}
	var got []string
	for _, e := range l.Entries {
		got = append(got, e.Note)
	}
	if !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
}

func TestLoadLedgerValidation(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		wantWhy string
	}{
		{
			name:    "subject is empty",
			json:    `[{"kind":"spawn_failed","subject":"","at":"2026-09-11T15:00:00Z","source":"relevo"}]`,
			wantWhy: "subject is empty",
		},
		{
			name:    "subject of another row",
			json:    `[{"kind":"rate_limited","subject":"openai","at":"2026-09-11T15:00:00Z","source":"relevo"}]`,
			wantWhy: `subject is "openai"`,
		},
		{
			name:    "at is zero",
			json:    `[{"kind":"spawn_failed","subject":"anthropic","source":"relevo"}]`,
			wantWhy: "at is zero",
		},
		{
			name: "until precedes at",
			json: `[{"kind":"spawn_failed","subject":"anthropic","at":"2026-09-11T15:00:00Z",
				"until":"2026-09-11T14:00:00Z","source":"relevo"}]`,
			wantWhy: "until precedes at",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for file, seed := range map[string]func(*testing.T, *db.DB, string, string){"shared": seedShared, "private": seedLocal} {
				stores := testStores(t)
				seed(t, stores, "anthropic", tt.json)
				_, err := LoadLedger(MachineGates(stores))
				if !errors.Is(err, ErrBadEntry) {
					t.Fatalf("%s: LoadLedger() err = %v, want errors.Is(..., ErrBadEntry)", file, err)
				}
				for _, want := range []string{"anthropic", "entry 0", tt.wantWhy} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("%s: LoadLedger() err %q does not contain %q", file, err, want)
					}
				}
			}
		})
	}
}

const (
	unknownKind   = `{"kind":"future_kind","subject":"anthropic","at":"2026-09-11T15:00:00Z","source":"relevo"}`
	unknownSource = `{"kind":"spawn_failed","subject":"future/subject","at":"2026-09-11T15:00:00Z","source":"future_source"}`
)

// TestLoadLedgerUnknownKindOrSourceIsPreserved pins that an entry whose kind
// or source this binary does not know is kept raw in Other instead of failing
// the whole ledger, so a record a newer relevo wrote survives a rollback.
func TestLoadLedgerUnknownKindOrSourceIsPreserved(t *testing.T) {
	known := `{"kind":"rate_limited","subject":"anthropic","at":"2026-09-11T15:00:00Z","source":"planner"}`

	stores := testStores(t)
	seedShared(t, stores, "anthropic", `[`+unknownKind+`,`+known+`]`)
	seedLocal(t, stores, "future/subject", `[`+unknownSource+`]`)

	l, err := LoadLedger(MachineGates(stores))
	if err != nil {
		t.Fatalf("LoadLedger() unexpected error: %v", err)
	}
	if len(l.Entries) != 1 || l.Entries[0].Kind != RateLimited {
		t.Fatalf("Entries = %+v, want the one known rate_limited entry", l.Entries)
	}
	if len(l.Other) != 2 {
		t.Fatalf("Other has %d entries, want 2: %v", len(l.Other), l.Other)
	}
	if !sameJSON(t, l.Other[0], unknownKind) || !sameJSON(t, l.Other[1], unknownSource) {
		t.Errorf("Other = %v, want the unknown entries preserved verbatim", l.Other)
	}
}

// TestAWriteCarriesUnknownEntries is the survival test: an unknown entry must ride
// through a write to its subject, of either kind and of a clear, untouched.
func TestAWriteCarriesUnknownEntries(t *testing.T) {
	stores := testStores(t)
	g := MachineGates(stores)
	seedShared(t, stores, "anthropic", `[`+unknownKind+`]`)
	seedLocal(t, stores, "future/subject", `[`+unknownSource+`]`)

	if err := g.Record(
		Entry{Kind: RateLimited, Subject: "anthropic", At: baseTime, Source: "planner"},
		Entry{Kind: SpawnFailed, Subject: "future/subject", At: baseTime, Source: "relevo"},
	); err != nil {
		t.Fatalf("Record: %v", err)
	}
	for _, entries := range []int{2, 1} {
		l, err := LoadLedger(g)
		if err != nil {
			t.Fatalf("LoadLedger: %v", err)
		}
		if len(l.Entries) != entries {
			t.Fatalf("Entries = %+v, want %d known ones", l.Entries, entries)
		}
		if len(l.Other) != 2 || !sameJSON(t, l.Other[0], unknownKind) || !sameJSON(t, l.Other[1], unknownSource) {
			t.Errorf("Other = %s, want the unknown entries preserved verbatim", l.Other)
		}
		if _, err := g.Clear(clearedBy("anthropic", ""), Event{At: baseTime, Kind: Cleared, Provider: "anthropic", Source: "planner"}); err != nil {
			t.Fatalf("Clear: %v", err)
		}
	}
}

// sameJSON reports whether raw and want encode the same JSON value, ignoring
// formatting differences.
func sameJSON(t *testing.T, raw json.RawMessage, want string) bool {
	t.Helper()
	var got, exp any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal raw %q: %v", raw, err)
	}
	if err := json.Unmarshal([]byte(want), &exp); err != nil {
		t.Fatalf("unmarshal want %q: %v", want, err)
	}
	return reflect.DeepEqual(got, exp)
}

func TestGated(t *testing.T) {
	now := time.Date(2026, 9, 11, 15, 0, 0, 0, time.UTC)
	refs := []string{
		"agy/google/m",
		"claude/anthropic/opus",
		"claude/anthropic/sonnet",
		"opencode/openrouter/z-ai/m",
	}
	providerOf := func(token string) string {
		return strings.Split(token, "/")[1]
	}

	l := Ledger{
		Entries: []Entry{
			{Kind: RateLimited, Subject: "anthropic", At: now, Source: "planner"},
			{Kind: SpawnFailed, Subject: "agy/google/m", At: now, Until: now.Add(10 * time.Minute), Source: "relevo"},
			{Kind: SpawnFailed, Subject: "opencode/openrouter/z-ai/m", At: now, Until: now.Add(-time.Minute), Source: "relevo"},
			{Kind: SpawnFailed, Subject: "claude/anthropic/haiku", At: now, Until: now.Add(10 * time.Minute), Source: "relevo"},
		},
	}

	got := Gated(l, refs, providerOf, now)

	wantTokens := []string{"agy/google/m", "claude/anthropic/opus", "claude/anthropic/sonnet"}
	if len(got) != len(wantTokens) {
		t.Fatalf("Gated() returned %d gates, want %d: %+v", len(got), len(wantTokens), got)
	}
	for i, tok := range wantTokens {
		if got[i].Token != tok {
			t.Errorf("gate %d token = %q, want %q", i, got[i].Token, tok)
		}
	}
	if got[0].Kind != SpawnFailed {
		t.Errorf("gate 0 kind = %v, want SpawnFailed", got[0].Kind)
	}
	if got[1].Kind != RateLimited || got[2].Kind != RateLimited {
		t.Errorf("gates 1,2 kind = %v, %v, want RateLimited", got[1].Kind, got[2].Kind)
	}

	if empty := Gated(Ledger{}, refs, providerOf, now); empty != nil {
		t.Errorf("Gated() on empty ledger = %v, want nil", empty)
	}
}

func TestGatedOrdersByTokenThenSince(t *testing.T) {
	now := time.Date(2026, 9, 11, 15, 0, 0, 0, time.UTC)
	refs := []string{"claude/anthropic/sonnet"}
	providerOf := func(token string) string {
		return strings.Split(token, "/")[1]
	}

	l := Ledger{
		Entries: []Entry{
			{Kind: SpawnFailed, Subject: "claude/anthropic/sonnet", At: now, Source: "relevo"},
			{Kind: SpawnFailed, Subject: "claude/anthropic/sonnet", At: now.Add(-time.Hour), Source: "relevo"},
		},
	}

	got := Gated(l, refs, providerOf, now)
	if len(got) != 2 {
		t.Fatalf("Gated() returned %d gates, want 2: %+v", len(got), got)
	}
	if !got[0].Since.Equal(now.Add(-time.Hour)) || !got[1].Since.Equal(now) {
		t.Errorf("gates not ordered by Since: got %v, %v", got[0].Since, got[1].Since)
	}
}

// clinePassPool is a two-account pool for the group cline-pass, the shape every
// account-pool assertion below needs.
func clinePassPool() account.Set {
	return account.Set{
		{Name: "cp1", Harness: account.OpenCode, Groups: []string{"cline-pass"}},
		{Name: "cp2", Harness: account.OpenCode, Groups: []string{"cline-pass"}},
	}
}

// TestGatedAccountPool pins the rule that a group@account entry gates its group
// only once every account in the pool is gated: until then the pick has
// somewhere to go, so the token is not gated.
func TestGatedAccountPool(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 9, 11, 15, 0, 0, 0, time.UTC)
	refs := []string{"opencode/cline-pass/m"}
	providerOf := func(token string) string { return strings.Split(token, "/")[1] }
	set := clinePassPool()

	partial := Ledger{Entries: []Entry{
		{Kind: RateLimited, Subject: "cline-pass@cp1", At: now, Source: "planner"},
	}}
	if got := Gated(partial, refs, providerOf, now, set); len(got) != 0 {
		t.Errorf("Gated() on a partially gated pool = %+v, want no gates", got)
	}

	full := Ledger{Entries: []Entry{
		{Kind: RateLimited, Subject: "cline-pass@cp1", At: now, Source: "planner"},
		{Kind: RateLimited, Subject: "cline-pass@cp2", At: now, Source: "planner"},
	}}
	got := Gated(full, refs, providerOf, now, set)
	if len(got) != 2 {
		t.Fatalf("Gated() on a fully gated pool returned %d gates, want one per account entry: %+v", len(got), got)
	}
	for i, g := range got {
		if g.Token != refs[0] || g.Kind != RateLimited {
			t.Errorf("gate %d = %+v, want RateLimited for %s", i, g, refs[0])
		}
	}
}

// TestGatedBareGroupWithAccounts: a bare group entry still gates every
// candidate of the group, whatever the pool holds.
func TestGatedBareGroupWithAccounts(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 9, 11, 15, 0, 0, 0, time.UTC)
	refs := []string{"opencode/cline-pass/m"}
	providerOf := func(token string) string { return strings.Split(token, "/")[1] }

	l := Ledger{Entries: []Entry{
		{Kind: RateLimited, Subject: "cline-pass", At: now, Source: "planner"},
	}}
	got := Gated(l, refs, providerOf, now, clinePassPool())
	if len(got) != 1 || got[0].Token != refs[0] {
		t.Errorf("Gated() with a bare group entry = %+v, want one gate for %s", got, refs[0])
	}
}

// TestOldFormatLedgerWithAccounts: an old-format ledger (bare group subjects,
// no "@") decodes and behaves unchanged even when accounts are configured.
func TestOldFormatLedgerWithAccounts(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 9, 11, 15, 0, 0, 0, time.UTC)
	doc := []byte(`[{"kind":"rate_limited","subject":"cline-pass","at":"2026-09-11T15:00:00Z","source":"planner"}]`)
	l, err := decode("cline-pass", doc)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	refs := []string{"opencode/cline-pass/m"}
	providerOf := func(token string) string { return strings.Split(token, "/")[1] }
	got := Gated(l, refs, providerOf, now, clinePassPool())
	if len(got) != 1 || got[0].Token != refs[0] {
		t.Errorf("Gated() on an old-format ledger = %+v, want one gate for %s", got, refs[0])
	}
}

// TestLimitedUntil pins which limits cover a login and that the last of them to end is
// the one reported, with one that a person must clear after all others.
func TestLimitedUntil(t *testing.T) {
	t.Parallel()
	soon, late := baseTime.Add(time.Hour), baseTime.Add(2*time.Hour)
	limit := func(subject string, until time.Time) Entry {
		return Entry{Kind: RateLimited, Subject: subject, Until: until}
	}
	for name, tc := range map[string]struct {
		subject string
		entries []Entry
		until   time.Time
		ok      bool
	}{
		"none":             {"test@cp1", nil, time.Time{}, false},
		"its own":          {"test@cp1", []Entry{limit("test@cp1", soon)}, soon, true},
		"its provider's":   {"test@cp1", []Entry{limit("test", soon)}, soon, true},
		"another login's":  {"test@cp1", []Entry{limit("test@cp2", soon)}, time.Time{}, false},
		"one login's":      {"test", []Entry{limit("test@cp1", soon)}, time.Time{}, false},
		"another provider": {"test@cp1", []Entry{limit("other", soon)}, time.Time{}, false},
		"ran out":          {"test@cp1", []Entry{limit("test@cp1", baseTime)}, time.Time{}, false},
		"another kind":     {"test", []Entry{{Kind: SpawnFailed, Subject: "test", Until: soon}}, time.Time{}, false},
		"the later first":  {"test@cp1", []Entry{limit("test", late), limit("test@cp1", soon)}, late, true},
		"the later last":   {"test@cp1", []Entry{limit("test", soon), limit("test@cp1", late)}, late, true},
		"uncleared first":  {"test@cp1", []Entry{limit("test", time.Time{}), limit("test@cp1", late)}, time.Time{}, true},
		"uncleared last":   {"test@cp1", []Entry{limit("test", late), limit("test@cp1", time.Time{})}, time.Time{}, true},
	} {
		if until, ok := (Ledger{Entries: tc.entries}).LimitedUntil(tc.subject, baseTime); ok != tc.ok || !until.Equal(tc.until) {
			t.Errorf("%s: LimitedUntil = %s, %v, want %s, %v", name, until, ok, tc.until, tc.ok)
		}
	}
}
