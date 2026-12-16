package relevo

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/store"
)

// clearedLimitRound is a stalled round with its report on disk whose limit was recorded
// and then lifted by a person.
func clearedLimitRound(t *testing.T) (Runtime, store.Binding, *fakeRunner) {
	t.Helper()
	fr := newFakeRunner()
	rt, b := accountRotateSetup(t, fr)
	rt = at(rt, 10*time.Minute)
	b = stallAlive(t, rt, b, jsonlLine(t, "opencode-errors/results.jsonl", 0), true)
	if err := os.WriteFile(rt.Store.ReportPath("webshop", 1), []byte("done"), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := reconcile(t, rt, b)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	liftGate(t, rt, b)
	return rt, b, fr
}

func liftGate(t *testing.T, rt Runtime, b store.Binding) {
	t.Helper()
	if _, removed, err := availability.Available(AvailabilityDeps(rt), b.BuilderCandidate, availability.ClearedByMasterMind); err != nil || removed != 1 {
		t.Fatalf("Available = %d, %v, want the one gate lifted", removed, err)
	}
}

func noteRunning(t *testing.T, rt Runtime, b store.Binding) {
	t.Helper()
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		for _, note := range []string{providerStallNotePrefix, resumedIdleNotePrefix} {
			if err := tx.AppendLog(b.Name, store.LogEntry{
				TS: rt.Now(), Round: b.Round, Direction: store.DirToMasterMind, Kind: store.KindSwitch, Confirmed: true, Note: note + " noted",
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("AppendLog: %v", err)
	}
}

func wantNoLimit(t *testing.T, rt Runtime) {
	t.Helper()
	if rl := rateLimitedEntries(loadLedger(t, rt)); len(rl) != 0 {
		t.Errorf("rate_limited entries = %+v, want none: the output is older than the clear", rl)
	}
}

// TestAClearedLimitStaysClearedAtTheExit pins that the exit of a stalled builder does
// not record again what its output already showed, while the report still says it.
func TestAClearedLimitStaysClearedAtTheExit(t *testing.T) {
	t.Parallel()
	rt, b, fr := clearedLimitRound(t)
	fr.script(b.Builder.PID, false)
	fr.exit(b.Builder.PID, 0)

	later := at(rt, 12*time.Minute)
	if _, err := reconcile(t, later, b); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	wantNoLimit(t, later)
	entries, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	last := entries[len(entries)-1]
	if last.Note != "unmarked" || !strings.Contains(last.Payload, "Provider rate-limited: ") {
		t.Errorf("last entry = %+v, want the unmarked close that names the limit", last)
	}
	if strings.Contains(last.Payload, "gated") || strings.Contains(last.Payload, "..") {
		t.Errorf("payload = %q, want no gate named: it was lifted", last.Payload)
	}
}

// TestTheReportNamesTheStoredGate pins that an unmarked close names the gate there is,
// with its own end, whether the exit recorded it or a tick of the stalled round did.
func TestTheReportNamesTheStoredGate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		line  int  // of the recorded provider errors
		ticks bool // a tick reads the limit before the exit does
		want  string
	}{
		{"the exit records it", 0, false, ""},
		{"a tick recorded it", 0, true, ""},
		{"the credits ran out", 1, false, "until cleared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fr := newFakeRunner()
			rt, b := accountRotateSetup(t, fr)
			rt = at(rt, 10*time.Minute)
			b = stallAlive(t, rt, b, jsonlLine(t, "opencode-errors/results.jsonl", tc.line), true)
			if err := os.WriteFile(rt.Store.ReportPath("webshop", 1), []byte("done"), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.ticks {
				var err error
				if b, err = reconcile(t, rt, b); err != nil {
					t.Fatalf("Reconcile: %v", err)
				}
				rt = at(rt, 12*time.Minute)
			}
			fr.script(b.Builder.PID, false)
			fr.exit(b.Builder.PID, 0)
			if _, err := reconcile(t, rt, b); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}

			rl := rateLimitedEntries(loadLedger(t, rt))
			if len(rl) == 0 {
				t.Fatal("no rate_limited entry, want the gate kept")
			}
			want := tc.want
			if want == "" {
				want = availability.GateUntilText(rl[0].Until)
			}
			entries, err := rt.Store.ReadLog("webshop")
			if err != nil {
				t.Fatalf("ReadLog: %v", err)
			}
			if last := entries[len(entries)-1]; !strings.Contains(last.Payload, "; gated "+want+".") {
				t.Errorf("payload = %q, want it gated %s", last.Payload, want)
			}
		})
	}
}

// TestAClearedLimitStaysClearedAtTheTimeout is the same at the end of the round's budget.
func TestAClearedLimitStaysClearedAtTheTimeout(t *testing.T) {
	t.Parallel()
	rt, b, _ := clearedLimitRound(t)
	b.RoundTimeoutMS = int((50 * time.Minute).Milliseconds())

	later := at(rt, 30*time.Minute)
	got, err := reconcile(t, later, b)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !strings.Contains(got.Halt, "has run past") {
		t.Errorf("Halt = %q, want the timeout", got.Halt)
	}
	wantNoLimit(t, later)
}

// TestAClearedOutageStaysCleared pins the same for the exit that waits for its scope: the
// switch is put off, so the next tick reads the same output.
func TestAClearedOutageStaysCleared(t *testing.T) {
	t.Parallel()
	rt, b, _ := busyScopeRuntime(t)
	runnerOf(t, rt).scopeStopErr = errors.New("unit is busy")
	b = outageExit(t, rt, b, jsonlLine(t, "agy-errors/results.jsonl", 6), 1)
	if _, err := reconcile(t, rt, b); !errors.Is(err, ErrScopeActive) {
		t.Fatalf("Reconcile = %v, want ErrScopeActive", err)
	}
	liftGate(t, rt, b)
	if _, err := reconcile(t, rt, b); !errors.Is(err, ErrScopeActive) {
		t.Fatalf("Reconcile after the clear = %v, want ErrScopeActive", err)
	}
	wantNoLimit(t, rt)
}

// TestAnotherOwnersLimitHidesNothing pins that a stalled round records its own limit
// when another owner's binding of the same name had one at another provider.
func TestAnotherOwnersLimitHidesNothing(t *testing.T) {
	t.Parallel()
	rt, b := accountRotateSetup(t, newFakeRunner())
	rt = at(rt, 10*time.Minute)
	b = stallAlive(t, rt, b, jsonlLine(t, "opencode-errors/results.jsonl", 0), true)
	if err := os.WriteFile(rt.Store.ReportPath("webshop", 1), []byte("done"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := availability.AppendEntryLocked(AvailabilityDeps(rt), availability.Entry{
		Kind: availability.RateLimited, Subject: "elsewhere", At: rt.Now(), Source: "relevo", Binding: "webshop",
	}); err != nil {
		t.Fatalf("AppendEntryLocked: %v", err)
	}
	if _, removed, err := availability.Available(AvailabilityDeps(rt), "elsewhere", availability.ClearedByMasterMind); err != nil || removed != 1 {
		t.Fatalf("Available = %d, %v, want the other limit lifted", removed, err)
	}
	if _, err := reconcile(t, rt, b); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if rl := rateLimitedEntries(loadLedger(t, rt)); len(rl) != 1 || rl[0].Subject != "test@cp2" {
		t.Errorf("rate_limited entries = %+v, want this round's own", rl)
	}
}

// TestALimitIsRecordedOnce pins what counts as the same limit: this binding, login and
// line since the round started. What differs in one of them is a new one, and so is
// every one when the history cannot be read.
func TestALimitIsRecordedOnce(t *testing.T) {
	t.Parallel()
	const line = "Error 429: limit reached. Resets in 23m"
	for name, tc := range map[string]struct {
		change func(*Runtime, *store.Binding) (text string)
		want   int
	}{
		"same":          {func(*Runtime, *store.Binding) string { return line }, 0},
		"another line":  {func(*Runtime, *store.Binding) string { return "Error 429: limit reached. Resets in 22m" }, 1},
		"another login": {func(_ *Runtime, b *store.Binding) string { b.BuilderAccount = "cp3"; return line }, 1},
		"another provider": {func(_ *Runtime, b *store.Binding) string {
			b.BuilderCandidate, b.BuilderAccount = "agy/other/m", ""
			return "Individual quota reached"
		}, 1},
		"a later round": {func(rt *Runtime, b *store.Binding) string {
			*rt = at(*rt, 12*time.Minute)
			b.RoundStartedAt = rt.Now()
			return line
		}, 1},
		"no history": {func(rt *Runtime, _ *store.Binding) string { rt.History, rt.DB = nil, nil; return line }, 1},
		"a history that cannot be read": {func(rt *Runtime, _ *store.Binding) string {
			rt.History = testHistoryDB(t)
			if err := rt.History.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			return line
		}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, b := accountRotateSetup(t, newFakeRunner())
			rt = at(rt, 10*time.Minute)
			if err := os.WriteFile(rt.Store.ReportPath("webshop", 1), []byte("done"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := gateHeadless(t, rt, b, line, 0, false); err != nil {
				t.Fatalf("gateOnLimit: %v", err)
			}
			liftGate(t, rt, b)
			// What is noted about a process that runs on does not make it a new one.
			noteRunning(t, at(rt, 11*time.Minute), b)
			text := tc.change(&rt, &b)
			_, m, handled, err := gateHeadless(t, rt, b, text, 0, false)
			if err != nil || handled || m.Line != text {
				t.Fatalf("gateOnLimit = %q, %v, %v, want the line and nothing handled", m.Line, handled, err)
			}
			if rl := rateLimitedEntries(loadLedger(t, rt)); len(rl) != tc.want {
				t.Errorf("rate_limited entries = %+v, want %d", rl, tc.want)
			}
		})
	}
}

// TestAResumedProcessHasItsOwnLimit pins that a process started inside a round records
// the line it printed itself, also when an earlier one printed the same: a resume keeps
// the round's clock.
func TestAResumedProcessHasItsOwnLimit(t *testing.T) {
	t.Parallel()
	const line = "Error 429: limit reached."
	rt, b := accountRotateSetup(t, newFakeRunner())
	rt = at(rt, 10*time.Minute)
	if err := os.WriteFile(rt.Store.ReportPath("webshop", 1), []byte("done"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := gateHeadless(t, rt, b, line, 0, false); err != nil {
		t.Fatalf("gateOnLimit: %v", err)
	}
	liftGate(t, rt, b)

	rt = at(rt, 12*time.Minute)
	started := b.RoundStartedAt
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		next, err := startRound(context.Background(), rt, tx, b, "go on", false)
		if err != nil {
			return err
		}
		b, _, err = settleResumed(tx, b, next, started, nil, "resumed", rt.Now())
		return err
	}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	for range 2 {
		if _, _, _, err := gateHeadless(t, rt, b, line, 0, false); err != nil {
			t.Fatalf("gateOnLimit of the resumed process: %v", err)
		}
		if rl := rateLimitedEntries(loadLedger(t, rt)); len(rl) != 1 {
			t.Errorf("rate_limited entries = %+v, want the resumed process's one", rl)
		}
	}
}

// TestALimitsLineIsCleanedBeforeItIsCut pins that an account's directory on the edge of
// what is kept leaves no piece of itself, in each of the three ways a line is recorded.
func TestALimitsLineIsCleanedBeforeItIsCut(t *testing.T) {
	t.Parallel()
	const dir = "/srv/logins/fuad-personal"
	for name, tc := range map[string]struct {
		start  string
		record func(*testing.T, Runtime, store.Binding, string)
	}{
		"limit": {"Individual quota reached ", func(t *testing.T, rt Runtime, b store.Binding, text string) {
			if _, _, _, err := gateHeadless(t, rt, b, text, 0, false); err != nil {
				t.Fatalf("gateOnLimit: %v", err)
			}
		}},
		"credit": {"insufficient credits ", func(t *testing.T, rt Runtime, b store.Binding, text string) {
			if _, _, _, err := gateHeadless(t, rt, b, text, 0, false); err != nil {
				t.Fatalf("gateOnLimit: %v", err)
			}
		}},
		"outage": {"UNAVAILABLE (code 503) ", func(t *testing.T, rt Runtime, b store.Binding, text string) {
			if err := rt.Store.WithLock(func(tx *store.Tx) error {
				_, _, err := gateOnOutage(context.Background(), rt, tx, b, text)
				return err
			}); err != nil {
				t.Fatalf("gateOnOutage: %v", err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, b := gateOnLimitSetup(t, newFakeRunner())
			rt.Accounts = account.Set{{Name: "work", Harness: account.Claude, Groups: []string{"test"}, ConfigDir: dir}}
			text := tc.start + strings.Repeat("x", 190-len(tc.start)) + dir + "/projects"
			tc.record(t, rt, b, text)

			rl := rateLimitedEntries(loadLedger(t, rt))
			if len(rl) != 1 {
				t.Fatalf("rate_limited entries = %+v, want one", rl)
			}
			if strings.Contains(rl[0].Note, "/srv") || !strings.HasPrefix(rl[0].Note, text[:190]+"<account w") {
				t.Errorf("note = %q, want the account's name in the place of its directory", rl[0].Note)
			}
			if kept, _, _ := strings.Cut(rl[0].Note, " -- "); len([]rune(kept)) != 200 {
				t.Errorf("note keeps %d characters of the line, want 200", len([]rune(kept)))
			}
		})
	}
}
