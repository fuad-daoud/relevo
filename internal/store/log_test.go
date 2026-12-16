package store

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/usage"
)

func TestAppendAndReadLog(t *testing.T) {
	s, name := seedBinding(t)

	first := LogEntry{TS: time.Now().UTC(), Round: 1, Direction: DirToBuilder, Kind: KindPrompt, Path: "/x/001-plan.md", Confirmed: true}
	second := LogEntry{TS: time.Now().UTC(), Round: 1, Direction: DirToMasterMind, Kind: KindReport, Path: "/x/001-report.md", Payload: "report ready"}

	for _, e := range []LogEntry{first, second} {
		if err := s.AppendLog(name, e); err != nil {
			t.Fatalf("AppendLog: %v", err)
		}
	}

	got, err := s.ReadLog(name)
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2", len(got))
	}
	if got[0].Kind != KindPrompt || got[1].Direction != DirToMasterMind {
		t.Errorf("entries out of order or mistyped: %+v", got)
	}
}

func TestPendingOnEmptyLogIsNotAnError(t *testing.T) {
	s, name := seedBinding(t)
	if _, found, err := s.PendingForMasterMind(name); err != nil || found {
		t.Fatalf("found=%v err=%v, want false/nil", found, err)
	}
}

func TestReadLogOnNeverWrittenLogIsNilNil(t *testing.T) {
	s, name := seedBinding(t)

	got, err := s.ReadLog(name)
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if got != nil {
		t.Errorf("got %+v, want nil", got)
	}
}

// TestSaveWithLogWritesBindingAndEntriesTogether pins the happy path.
func TestSaveWithLogWritesBindingAndEntriesTogether(t *testing.T) {
	s, name := seedBinding(t)

	b, err := s.Load(name)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	b.State = StateNeedsYou

	e1 := LogEntry{Round: 1, Direction: DirToBuilder, Kind: KindPrompt, Confirmed: true}
	e2 := LogEntry{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Payload: "done"}

	if err := s.WithLock(func(tx *Tx) error {
		return tx.SaveWithLog(b, e1, e2)
	}); err != nil {
		t.Fatalf("SaveWithLog: %v", err)
	}

	got, err := s.Load(name)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.State != StateNeedsYou {
		t.Errorf("State = %q, want %q", got.State, StateNeedsYou)
	}

	entries, err := s.ReadLog(name)
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2", len(entries))
	}
	if entries[0].Kind != KindPrompt || entries[1].Kind != KindReport {
		t.Errorf("entries out of order: %+v", entries)
	}
	if entries[0].Seq != 1 || entries[1].Seq != 2 {
		t.Errorf("seqs = %d,%d, want 1,2", entries[0].Seq, entries[1].Seq)
	}
	for i, e := range entries {
		if e.TS.IsZero() {
			t.Errorf("entry %d has zero TS", i)
		}
	}
}

// TestSaveWithLogWritesNothingWhenAnEntryFails pins all-or-nothing: the second
// entry passes the cap, so neither it nor the binding's new state may survive.
func TestSaveWithLogWritesNothingWhenAnEntryFails(t *testing.T) {
	s, name := seedBinding(t)
	s.logCap = 5

	// Seed the log with entries below the cap through the database.
	for i := 0; i < s.maxLog()-1; i++ {
		if err := s.AppendLog(name, LogEntry{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Payload: "x", Confirmed: true}); err != nil {
			t.Fatalf("seed log: %v", err)
		}
	}
	seeded, err := s.ReadLog(name)
	if err != nil {
		t.Fatalf("ReadLog (the seed): %v", err)
	}
	if len(seeded) != s.maxLog()-1 {
		t.Fatalf("seeded %d entries, want %d", len(seeded), s.maxLog()-1)
	}

	b, err := s.Load(name)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	oldState := b.State
	b.State = StateNeedsYou

	err = s.WithLock(func(tx *Tx) error {
		return tx.SaveWithLog(b,
			LogEntry{Round: 1, Direction: DirToBuilder, Kind: KindPrompt, Confirmed: true},
			LogEntry{Round: 1, Direction: DirToBuilder, Kind: KindPrompt, Confirmed: true})
	})
	if err == nil {
		t.Fatal("SaveWithLog: got nil error, want a cap failure")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("error = %q, want it to mention the log exceeding the bound", err.Error())
	}

	got, err := s.Load(name)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.State != oldState {
		t.Errorf("State = %q, want the old %q: the binding must not have been saved", got.State, oldState)
	}
	if entries, err := s.ReadLog(name); err != nil || len(entries) != s.maxLog()-1 {
		t.Errorf("entries = %d, %v; want %d: nothing may have been appended", len(entries), err, s.maxLog()-1)
	}
}

func TestAppendLogTakesLockOnlyOnce(t *testing.T) {
	s, name := seedBinding(t)

	err := s.WithLock(func(tx *Tx) error {
		return tx.AppendLog(name, LogEntry{Round: 1, Direction: DirToBuilder, Kind: KindPrompt, Confirmed: true})
	})
	if err != nil {
		t.Fatalf("WithLock append: %v", err)
	}

	got, err := s.ReadLog(name)
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d entries, want 1", len(got))
	}
}

// TestAppendLogRefusesASymlinkedBindingDir pins that an append does not create
// the binding directory through a symlink: the append fails before any event
// row is written and the link's target stays empty.
func TestAppendLogRefusesASymlinkedBindingDir(t *testing.T) {
	s, name := seedBinding(t)

	target := t.TempDir()
	if err := os.Remove(s.Dir(name)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, s.Dir(name)); err != nil {
		t.Fatal(err)
	}

	err := s.WithLock(func(tx *Tx) error {
		return tx.AppendLog(name, LogEntry{Round: 1, Direction: DirToBuilder, Kind: KindPrompt, Confirmed: true})
	})
	if err == nil {
		t.Fatal("AppendLog: got nil error, want a refusal")
	}

	got, err := os.ReadDir(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("target holds %d entries, want it empty", len(got))
	}
	entries, err := s.ReadLog(name)
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("log holds %d entries, want it empty", len(entries))
	}
}

func TestKindExitIsDistinct(t *testing.T) {
	kinds := []Kind{KindPrompt, KindReport, KindQuestion, KindAnswer, KindDiff, KindDrift, KindFork, KindPick, KindSwitch, KindAsk, KindFindings, KindExit}
	seen := map[Kind]bool{}
	for _, k := range kinds {
		if seen[k] {
			t.Errorf("duplicate kind %q", k)
		}
		seen[k] = true
	}
	if KindExit != "exit" {
		t.Errorf("KindExit = %q, want exit", KindExit)
	}
}

func TestLogEntryCommitFactsRoundTripAndAreOmittedWhenUnknown(t *testing.T) {
	data, err := json.Marshal(LogEntry{Kind: KindDiff})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	for _, key := range []string{"commits", "tree"} {
		if _, ok := decoded[key]; ok {
			t.Errorf("expected %s to be omitted when unknown, got JSON: %s", key, data)
		}
	}

	in := LogEntry{Kind: KindDiff, Commits: 3, Tree: "clean"}
	data, err = json.Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var out LogEntry
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.Commits != 3 || out.Tree != "clean" {
		t.Errorf("round trip: got %+v, want %+v", out, in)
	}
}

// TestLogSeqNumbering pins that appendLog assigns the next position -- also
// when the caller supplied one.
func TestLogSeqNumbering(t *testing.T) {
	cases := []struct {
		name    string
		appends []LogEntry
		want    []int
	}{
		{
			name: "append assigns consecutive seqs",
			appends: []LogEntry{
				{Round: 1, Direction: DirToBuilder, Kind: KindPrompt},
				{Round: 1, Direction: DirToBuilder, Kind: KindPrompt},
				{Round: 1, Direction: DirToBuilder, Kind: KindPrompt},
				// A caller-supplied Seq is overwritten: appendLog owns the
				// numbering.
				{Seq: 99, Round: 1, Direction: DirToBuilder, Kind: KindPrompt},
			},
			want: []int{1, 2, 3, 4},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, name := seedBinding(t)
			for _, e := range tc.appends {
				if err := s.AppendLog(name, e); err != nil {
					t.Fatalf("AppendLog: %v", err)
				}
			}
			got, err := s.ReadLog(name)
			if err != nil {
				t.Fatalf("ReadLog: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %d entries, want %d", len(got), len(tc.want))
			}
			for i, want := range tc.want {
				if got[i].Seq != want {
					t.Errorf("entry %d Seq = %d, want %d", i, got[i].Seq, want)
				}
			}
		})
	}
}

func TestReadLogAfter(t *testing.T) {
	s, name := seedBinding(t)

	for i := 1; i <= 3; i++ {
		if err := s.AppendLog(name, LogEntry{Round: 1, Direction: DirToBuilder, Kind: KindPrompt}); err != nil {
			t.Fatalf("AppendLog %d: %v", i, err)
		}
	}

	got, err := s.ReadLogAfter(name, 2)
	if err != nil {
		t.Fatalf("ReadLogAfter(2): %v", err)
	}
	if len(got) != 1 || got[0].Seq != 3 {
		t.Fatalf("ReadLogAfter(2) = %+v, want just Seq 3", got)
	}

	if none, err := s.ReadLogAfter(name, 3); err != nil || none != nil {
		t.Errorf("ReadLogAfter(3) = %+v, %v; want nil, nil", none, err)
	}

	all, err := s.ReadLogAfter(name, 0)
	if err != nil {
		t.Fatalf("ReadLogAfter(0): %v", err)
	}
	if len(all) != 3 {
		t.Errorf("ReadLogAfter(0) returned %d entries, want 3", len(all))
	}
}

func TestReadLogAfterOfAnUnknownNameIsEmpty(t *testing.T) {
	s, _ := seedBinding(t)

	got, err := s.ReadLogAfter("nobody", 0)
	if err != nil || len(got) != 0 {
		t.Errorf("ReadLogAfter of an unknown name = %+v, %v, want no entries and no error", got, err)
	}
}

func TestLogEntryUsageRoundTrip(t *testing.T) {
	s, name := seedBinding(t)
	with := LogEntry{
		TS: time.Unix(1, 0).UTC(), Round: 3, Direction: DirToMasterMind, Kind: KindReport, Payload: "p",
		Usage: &usage.Usage{Harness: "claude", Provider: "anthropic", Model: "claude-sonnet-5", DurationMS: 4200,
			Tokens: usage.Tokens{In: 1, CacheRead: 2, CacheWrite: 3, Out: 4},
			Cost:   usage.Cost{USD: 0.5, Basis: usage.Measured}, Samples: 1},
	}
	without := LogEntry{TS: time.Unix(2, 0).UTC(), Round: 3, Direction: DirToMasterMind, Kind: KindReport, Payload: "q"}
	if err := s.AppendLog(name, with); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendLog(name, without); err != nil {
		t.Fatal(err)
	}
	got, err := s.ReadLog(name)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Usage == nil || *got[0].Usage != *with.Usage {
		t.Errorf("usage round trip: %+v", got[0].Usage)
	}
	if got[1].Usage != nil {
		t.Errorf("an entry without usage must read back nil, got %+v", got[1].Usage)
	}
	raw, _ := json.Marshal(without)
	if strings.Contains(string(raw), "usage") {
		t.Errorf("an entry without usage must marshal byte-identically to before: %s", raw)
	}
}

// TestPendingForMasterMindReturnsArrivalOrder pins oldest-first delivery: a
// report queued before a question and a drift note must be delivered first.
func TestPendingForMasterMindReturnsArrivalOrder(t *testing.T) {
	s, name := seedBinding(t)

	for _, e := range []LogEntry{
		{Round: 3, Direction: DirToMasterMind, Kind: KindReport, Payload: "report r3"},
		{Round: 3, Direction: DirToMasterMind, Kind: KindQuestion, Payload: "question r3"},
		{Round: 3, Direction: DirToMasterMind, Kind: KindDrift, Payload: "drift r3"},
	} {
		if err := s.AppendLog(name, e); err != nil {
			t.Fatalf("AppendLog: %v", err)
		}
	}

	for i, w := range []string{"report r3", "question r3", "drift r3"} {
		var got LogEntry
		var idx int
		var ok bool
		err := s.WithLock(func(tx *Tx) error {
			var err error
			got, idx, ok, err = tx.PendingForMasterMind(name)
			return err
		})
		if err != nil || !ok {
			t.Fatalf("delivery %d: PendingForMasterMind ok=%v err=%v", i, ok, err)
		}
		if got.Payload != w {
			t.Fatalf("delivery %d = %q, want %q", i, got.Payload, w)
		}
		if err := s.ConfirmIndex(name, idx, ""); err != nil {
			t.Fatalf("ConfirmIndex: %v", err)
		}
	}

	if _, found, err := s.PendingForMasterMind(name); err != nil || found {
		t.Fatalf("queue not drained: found=%v err=%v", found, err)
	}
}

func TestPendingForMasterMindThrough(t *testing.T) {
	s, name := seedBinding(t)

	for _, e := range []LogEntry{
		{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Payload: "report r1"},
		{Round: 1, Direction: DirToBuilder, Kind: KindPrompt, Payload: "plan r1", Confirmed: true},
		{Round: 2, Direction: DirToMasterMind, Kind: KindReport, Payload: "report r2"},
		{Round: 3, Direction: DirToMasterMind, Kind: KindReport, Payload: "report r3"},
		{Round: 1, Direction: DirToMasterMind, Kind: KindQuestion, Payload: "question r1", Confirmed: true},
	} {
		if err := s.AppendLog(name, e); err != nil {
			t.Fatalf("AppendLog: %v", err)
		}
	}

	through := func(round int) []PendingEntry {
		t.Helper()
		var got []PendingEntry
		if err := s.WithLock(func(tx *Tx) error {
			var err error
			got, err = tx.PendingForMasterMindThrough(name, round)
			return err
		}); err != nil {
			t.Fatalf("PendingForMasterMindThrough(%d): %v", round, err)
		}
		return got
	}

	got := through(2)
	if len(got) != 2 {
		t.Fatalf("Through(2) returned %d entries, want 2: %+v", len(got), got)
	}
	if got[0].Entry.Payload != "report r1" || got[0].Idx != 0 {
		t.Errorf("Through(2)[0] = (idx %d, %q), want (0, report r1)", got[0].Idx, got[0].Entry.Payload)
	}
	if got[1].Entry.Payload != "report r2" || got[1].Idx != 2 {
		t.Errorf("Through(2)[1] = (idx %d, %q), want (2, report r2)", got[1].Idx, got[1].Entry.Payload)
	}

	got = through(0)
	if len(got) != 3 {
		t.Fatalf("Through(0) returned %d entries, want 3: %+v", len(got), got)
	}
	for i, want := range []string{"report r1", "report r2", "report r3"} {
		if got[i].Entry.Payload != want {
			t.Errorf("Through(0)[%d] = %q, want %q", i, got[i].Entry.Payload, want)
		}
	}
}

func TestConfirmIndexConfirmsOnlyTheNamedEntry(t *testing.T) {
	s, name := seedBinding(t)

	for _, e := range []LogEntry{
		{Round: 1, Direction: DirToBuilder, Kind: KindPrompt, Confirmed: true},
		{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Payload: "first"},
		{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Payload: "second"},
	} {
		if err := s.AppendLog(name, e); err != nil {
			t.Fatalf("AppendLog: %v", err)
		}
	}

	// Confirm the OLDER of the two pending entries: index 2 would pin nothing,
	// since an implementation that ignored idx and confirmed the newest would
	// pass.
	if err := s.ConfirmIndex(name, 1, ""); err != nil {
		t.Fatalf("ConfirmIndex: %v", err)
	}

	entries, err := s.ReadLog(name)
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if !entries[1].Confirmed {
		t.Error("index 1 not confirmed; ConfirmIndex must confirm the index it was given")
	}
	if entries[2].Confirmed {
		t.Error("index 2 confirmed; ConfirmIndex must confirm ONLY the index it was given")
	}
	if entries[1].DeliveredAt == nil {
		t.Error("DeliveredAt not stamped on the confirmed entry")
	}
}

func TestConfirmIndexClearsPending(t *testing.T) {
	s, name := seedBinding(t)
	if err := s.AppendLog(name, LogEntry{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Payload: "x"}); err != nil {
		t.Fatalf("AppendLog: %v", err)
	}

	if err := s.ConfirmIndex(name, 0, ""); err != nil {
		t.Fatalf("ConfirmIndex: %v", err)
	}

	if _, found, err := s.PendingForMasterMind(name); err != nil || found {
		t.Fatalf("still pending after confirm: found=%v err=%v", found, err)
	}
}

// TestAdmitIndexMarksButDoesNotConfirm pins the admit marker: it is written
// into the entry's JSON, it is not a confirmation, a later confirm keeps it,
// and a second admit leaves the original stamp alone.
func TestAdmitIndexMarksButDoesNotConfirm(t *testing.T) {
	s, name := seedBinding(t)
	if err := s.AppendLog(name, LogEntry{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Payload: "x"}); err != nil {
		t.Fatalf("AppendLog: %v", err)
	}

	if err := s.AdmitIndex(name, 0); err != nil {
		t.Fatalf("AdmitIndex: %v", err)
	}

	entries, err := s.ReadLog(name)
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if entries[0].AdmittedAt == nil {
		t.Error("AdmittedAt = nil, want the entry stamped admitted")
	}
	if entries[0].Confirmed {
		t.Error("an admit must not confirm the entry: only a session read-back may")
	}

	// The admit is not a confirmation, so a later confirm still writes its own
	// keys and keeps the admit with them.
	if err := s.ConfirmIndex(name, 0, "channel"); err != nil {
		t.Fatalf("ConfirmIndex: %v", err)
	}
	stored := bindingEvents(t, s, name)
	if len(stored) != 1 {
		t.Fatalf("stored events = %d, want 1", len(stored))
	}
	if !strings.Contains(stored[0].JSON, `"admitted_at"`) {
		t.Errorf("confirmed entry = %s, want the admitted key kept", stored[0].JSON)
	}
	if !strings.Contains(stored[0].JSON, `"confirmed":true`) {
		t.Errorf("confirmed entry = %s, want it confirmed", stored[0].JSON)
	}
	if !strings.Contains(stored[0].JSON, `"seq":1`) {
		t.Errorf("confirmed entry = %s, want the seq written through", stored[0].JSON)
	}

	// A second admit is idempotent: the original stamp stands.
	if err := s.AdmitIndex(name, 0); err != nil {
		t.Fatalf("second AdmitIndex: %v", err)
	}
}

// TestClearAdmitIndexUnadmitsWithoutConfirming is the mirror of the admit test:
// clearing drops the stamp, keeps the entry pending, puts it back in the
// claimable scan, and writes through the seq while leaving every other key alone.
func TestClearAdmitIndexUnadmitsWithoutConfirming(t *testing.T) {
	s, name := seedBinding(t)
	if err := s.AppendLog(name, LogEntry{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Payload: "x"}); err != nil {
		t.Fatalf("AppendLog: %v", err)
	}
	if err := s.AdmitIndex(name, 0); err != nil {
		t.Fatalf("AdmitIndex: %v", err)
	}

	var claimable bool
	if err := s.WithLock(func(tx *Tx) error {
		_, _, found, err := tx.ClaimableForMasterMind(name)
		claimable = found
		return err
	}); err != nil {
		t.Fatalf("ClaimableForMasterMind: %v", err)
	}
	if claimable {
		t.Fatal("an admitted entry must not be claimable before it is cleared")
	}

	if err := s.ClearAdmitIndex(name, 0); err != nil {
		t.Fatalf("ClearAdmitIndex: %v", err)
	}

	entries, err := s.ReadLog(name)
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if entries[0].AdmittedAt != nil {
		t.Error("AdmittedAt is still set, want the admit cleared")
	}
	if entries[0].Confirmed {
		t.Error("clearing an admit must not confirm the entry: only a session read-back may")
	}
	if entries[0].Payload != "x" || entries[0].Round != 1 {
		t.Errorf("entry = %+v, want the payload and round untouched by the clear", entries[0])
	}
	if _, pending, err := s.PendingForMasterMind(name); err != nil || !pending {
		t.Errorf("a cleared entry stays pending: pending=%v err=%v", pending, err)
	}
	if err := s.WithLock(func(tx *Tx) error {
		_, idx, found, err := tx.ClaimableForMasterMind(name)
		if err != nil {
			return err
		}
		if !found || idx != 0 {
			t.Errorf("claimable = (idx %d, found %v), want the cleared entry at index 0", idx, found)
		}
		return nil
	}); err != nil {
		t.Fatalf("ClaimableForMasterMind: %v", err)
	}

	stored := bindingEvents(t, s, name)
	if len(stored) != 1 {
		t.Fatalf("stored events = %d, want 1", len(stored))
	}
	if strings.Contains(stored[0].JSON, `"admitted_at"`) {
		t.Errorf("stored entry = %s, want the admitted key gone", stored[0].JSON)
	}
	if !strings.Contains(stored[0].JSON, `"seq":1`) {
		t.Errorf("stored entry = %s, want the seq written through", stored[0].JSON)
	}

	// A second clear is idempotent: there is no stamp left to remove.
	if err := s.ClearAdmitIndex(name, 0); err != nil {
		t.Fatalf("second ClearAdmitIndex: %v", err)
	}
}

// TestClearAdmitIndexLeavesAConfirmedEntryAlone keeps the clear out of a
// settlement's way: a confirmed entry has nothing left to un-admit, so the
// stored keys are not rewritten at all.
func TestClearAdmitIndexLeavesAConfirmedEntryAlone(t *testing.T) {
	s, name := seedBinding(t)
	if err := s.AppendLog(name, LogEntry{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Payload: "x"}); err != nil {
		t.Fatalf("AppendLog: %v", err)
	}
	if err := s.AdmitIndex(name, 0); err != nil {
		t.Fatalf("AdmitIndex: %v", err)
	}
	if err := s.ConfirmIndex(name, 0, "deliverer:opencode"); err != nil {
		t.Fatalf("ConfirmIndex: %v", err)
	}

	if err := s.ClearAdmitIndex(name, 0); err != nil {
		t.Fatalf("ClearAdmitIndex: %v", err)
	}

	entries, err := s.ReadLog(name)
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if !entries[0].Confirmed {
		t.Error("a clear must never un-confirm an entry")
	}
	stored := bindingEvents(t, s, name)
	if len(stored) != 1 {
		t.Fatalf("stored events = %d, want 1", len(stored))
	}
	if !strings.Contains(stored[0].JSON, `"confirmed":true`) {
		t.Errorf("stored entry = %s, want the confirmed keys untouched", stored[0].JSON)
	}
}

// TestClearAdmitIndexRefusesABadNameOrIndex keeps the two guards admitIndex
// takes: the name is refused before it becomes a path, and an index outside the
// log is an error rather than a silent no-op.
func TestClearAdmitIndexRefusesABadNameOrIndex(t *testing.T) {
	s, name := seedBinding(t)
	if err := s.AppendLog(name, LogEntry{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Payload: "x"}); err != nil {
		t.Fatalf("AppendLog: %v", err)
	}
	if err := s.AdmitIndex(name, 0); err != nil {
		t.Fatalf("AdmitIndex: %v", err)
	}

	if err := s.ClearAdmitIndex("../escape", 0); err == nil {
		t.Error("ClearAdmitIndex with an invalid name must fail")
	}
	for _, idx := range []int{-1, 1, 99} {
		if err := s.ClearAdmitIndex(name, idx); err == nil {
			t.Errorf("ClearAdmitIndex with index %d must fail: the log has 1 entry", idx)
		}
	}

	entries, err := s.ReadLog(name)
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if entries[0].AdmittedAt == nil {
		t.Error("a refused clear must leave the admit in place")
	}
}

// TestClaimableSkipsAdmitted pins the split: the claimable scans skip an entry a
// push route admitted, while the pending scans -- which the deliverer and the
// status row use -- still see it.
func TestClaimableSkipsAdmitted(t *testing.T) {
	s, name := seedBinding(t)

	for _, e := range []LogEntry{
		{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Payload: "first"},
		{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Payload: "second"},
	} {
		if err := s.AppendLog(name, e); err != nil {
			t.Fatalf("AppendLog: %v", err)
		}
	}

	if err := s.AdmitIndex(name, 0); err != nil {
		t.Fatalf("AdmitIndex: %v", err)
	}

	var (
		got LogEntry
		idx int
		ok  bool
	)
	if err := s.WithLock(func(tx *Tx) error {
		var err error
		got, idx, ok, err = tx.ClaimableForMasterMind(name)
		return err
	}); err != nil {
		t.Fatalf("ClaimableForMasterMind: %v", err)
	}
	if !ok || got.Payload != "second" || idx != 1 {
		t.Fatalf("claimable = (%q, idx %d, ok %v), want second at index 1", got.Payload, idx, ok)
	}

	var through []PendingEntry
	if err := s.WithLock(func(tx *Tx) error {
		var err error
		through, err = tx.ClaimableForMasterMindThrough(name, 0)
		return err
	}); err != nil {
		t.Fatalf("ClaimableForMasterMindThrough: %v", err)
	}
	if len(through) != 1 || through[0].Entry.Payload != "second" {
		t.Fatalf("claimable through = %+v, want only the second payload", through)
	}

	pending, found, err := s.PendingForMasterMind(name)
	if err != nil || !found || pending.Payload != "first" {
		t.Errorf("PendingForMasterMind = (%q, %v, %v), want the admitted first payload", pending.Payload, found, err)
	}
}

func TestConfirmIndexRejectsAnIndexOutsideTheLog(t *testing.T) {
	s, name := seedBinding(t)
	if err := s.AppendLog(name, LogEntry{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Payload: "x"}); err != nil {
		t.Fatalf("AppendLog: %v", err)
	}

	if err := s.ConfirmIndex(name, 7, ""); err == nil {
		t.Fatal("ConfirmIndex(7) on a 1-entry log returned nil; an out-of-range index is a caller bug")
	}
}

func TestConfirmIndexKeepsSeq(t *testing.T) {
	s, name := seedBinding(t)

	for _, e := range []LogEntry{
		{Round: 1, Direction: DirToBuilder, Kind: KindPrompt, Confirmed: true},
		{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Payload: "done"},
		{Round: 2, Direction: DirToBuilder, Kind: KindPrompt, Confirmed: true},
	} {
		if err := s.AppendLog(name, e); err != nil {
			t.Fatalf("seed log: %v", err)
		}
	}

	if err := s.ConfirmIndex(name, 1, ""); err != nil {
		t.Fatalf("ConfirmIndex: %v", err)
	}

	got, err := s.ReadLog(name)
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	for i, e := range got {
		if e.Seq != i+1 {
			t.Errorf("confirmed entry %d: Seq = %d, want %d", i, e.Seq, i+1)
		}
	}

	// The rewrite writes Seq through: the second entry's entry_json now
	// carries "seq":2.
	stored := bindingEvents(t, s, name)
	if len(stored) != 3 {
		t.Fatalf("stored events = %d, want 3", len(stored))
	}
	if !strings.Contains(stored[1].JSON, `"seq":2`) {
		t.Errorf("second entry_json = %s, want it to contain %q", stored[1].JSON, `"seq":2`)
	}
}

// TestConfirmIndexPreservesUnknownKeys pins that a key a newer relevo wrote
// survives, and every unchanged line keeps its bytes.
func TestConfirmIndexPreservesUnknownKeys(t *testing.T) {
	s, name := seedBinding(t)

	before := []string{
		`{"seq":1,"ts":"2026-09-10T10:00:00.000Z","round":1,"direction":"to_builder","kind":"plan","confirmed":true,"future_key":1}`,
		`{"seq":2,"ts":"2026-09-10T10:00:01.000Z","round":1,"direction":"to_planner","kind":"report","confirmed":false,"future_key":1}`,
		`{"seq":3,"ts":"2026-09-10T10:01:00.000Z","round":2,"direction":"to_builder","kind":"plan","confirmed":true,"future_key":1}`,
	}
	putEventJSON(t, s, name, before)

	// Confirm the middle line, so both a changed line and unchanged lines on
	// either side are exercised.
	if err := s.ConfirmIndex(name, 1, "channel"); err != nil {
		t.Fatalf("ConfirmIndex: %v", err)
	}

	stored := bindingEvents(t, s, name)
	if len(stored) != len(before) {
		t.Fatalf("stored events = %d, want %d", len(stored), len(before))
	}
	if stored[0].JSON != before[0] {
		t.Errorf("unchanged entry 0 changed:\n got %s\nwant %s", stored[0].JSON, before[0])
	}
	if stored[2].JSON != before[2] {
		t.Errorf("unchanged entry 2 changed:\n got %s\nwant %s", stored[2].JSON, before[2])
	}
	for i, ev := range stored {
		if !strings.Contains(ev.JSON, `"future_key":1`) {
			t.Errorf("entry %d lost future_key: %s", i, ev.JSON)
		}
	}
	if !strings.Contains(stored[1].JSON, `"confirmed":true`) {
		t.Errorf("confirmed entry = %s, want it confirmed", stored[1].JSON)
	}
	if !strings.Contains(stored[1].JSON, `"route":"channel"`) {
		t.Errorf("confirmed entry = %s, want the route recorded", stored[1].JSON)
	}
}
