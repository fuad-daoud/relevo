package store

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/usage"
)

// oldRound is round 1 as the binding of that id on zen had it.
func oldRound(t *testing.T, s *Store, recordID, server string, files map[string]string) CollectedRound {
	t.Helper()
	c := CollectedRound{
		RecordID: recordID, Round: 1, Manifest: []byte(`{"of":"` + server + `"}`), Old: &OldRound{Server: "Zen.lan", RecordID: server},
	}
	for name, body := range files {
		f := arrive(t, s, body)
		f.Name = name
		c.Files = append(c.Files, f)
	}
	return c
}

// filesHere returns the saved files of a binding by name, with their contents.
func filesHere(t *testing.T, s *Store, recordID string) map[string]string {
	t.Helper()
	files, err := s.SavedFiles(recordID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range files {
		r, err := s.OpenSaved(f.Hash)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Close() // it was only read
		out[f.Name] = string(body)
	}
	return out
}

// sentLongAgo is a binding that is off the live list, with these files of round 1.
func sentLongAgo(t *testing.T, s *Store, files map[string]string) (recordID string) {
	t.Helper()
	save(t, s, Binding{Name: "webshop", CWD: t.TempDir(), Round: 2, State: StateDone})
	id, err := s.RecordID("webshop")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.WithLock(func(tx *Tx) error {
		for name, body := range files {
			if err := tx.PutRoundFile("webshop", 1, s.Dir("webshop")+"/"+name, []byte(body)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("webshop"); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestMergeKeepsEveryFileOfBoth merges two records of a server into one round here, each of
// them more than once, and one again after it has grown. Every contents of either side stays
// under a name.
func TestMergeKeepsEveryFileOfBoth(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	mine := map[string]string{
		"001-same.md": "same", "001-cut.jsonl": "one\ntwo\n", "001-whole.md": "# the report",
		"001-report.md": "mine", "001-mine.md": "only here", "001-both.md": "mine too",
	}
	id := sentLongAgo(t, s, mine)
	first := oldRound(t, s, id, "01FIRST", map[string]string{
		"001-same.md": "same", "001-cut.jsonl": "one\ntwo\nthree\n", "001-whole.md": "report",
		"001-report.md": "theirs", "001-theirs.md": "only there", "001-both.md": "theirs too", "001-both.md.server-zen-lan": "a file of that name",
	})
	second := oldRound(t, s, id, "01SECOND", map[string]string{
		"001-same.md": "same", "001-cut.jsonl": "one\n", "001-report.md": "others", "001-theirs.md": "only there",
	})
	want := map[string]string{
		"001-same.md": "same", "001-mine.md": "only here", "001-theirs.md": "only there",
		"001-cut.jsonl": "one\ntwo\nthree\n", "001-cut.jsonl.partial": "one\ntwo\n", "001-cut.jsonl.partial-2": "one\n",
		"001-whole.md": "# the report", "001-whole.md.partial": "report",
		"001-report.md": "mine", "001-report.md.server-zen-lan": "theirs", "001-report.md.server-zen-lan-2": "others",
		"001-both.md": "mine too", "001-both.md.server-zen-lan": "a file of that name", "001-both.md.server-zen-lan-2": "theirs too",
		"001-server-round-01FIRST.json": `{"of":"01FIRST"}`, "001-server-round-01SECOND.json": `{"of":"01SECOND"}`,
	}
	for _, c := range []CollectedRound{first, first, second, first, second} {
		if err := take(s, c); err != nil {
			t.Fatal(err)
		}
	}
	if got := filesHere(t, s, id); !maps.Equal(got, want) {
		t.Errorf("the merged round has\n%q, want\n%q", got, want)
	}
	for _, c := range []CollectedRound{first, second, oldRound(t, s, id, "01THIRD", nil)} {
		if here, err := s.HasCollected(c); err != nil || here != (c.Old.RecordID != "01THIRD") {
			t.Errorf("HasCollected of %s = %v, %v", c.Old.RecordID, here, err)
		}
	}

	grown := oldRound(t, s, id, "01FIRST", map[string]string{"001-report.md": "theirs, longer"})
	if err := take(s, grown); err != nil {
		t.Fatal(err)
	}
	want["001-report.md.server-zen-lan-3"] = "theirs, longer"
	if got := filesHere(t, s, id); !maps.Equal(got, want) {
		t.Errorf("the round that grew has\n%q, want\n%q", got, want)
	}
}

// TestMergeLeavesTheNameToAFileThatStillLiesHere has the server's copy the longer one of a
// file that is in the directory of a live binding. The next save of that directory writes the
// file under its name again, so the server's must have another.
func TestMergeLeavesTheNameToAFileThatStillLiesHere(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	save(t, s, Binding{Name: "webshop", CWD: t.TempDir(), Round: 2, State: StateActive})
	write(t, s.ReportPath("webshop", 1), "the rep")
	id, err := s.RecordID("webshop")
	if err != nil {
		t.Fatal(err)
	}
	c := oldRound(t, s, id, "01THERE", map[string]string{"001-report.md": "the report"})
	for range 2 {
		if err := take(s, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Delete("webshop"); err != nil { // which saves what lies there once more
		t.Fatal(err)
	}
	got := filesHere(t, s, id)
	if got["001-report.md"] != "the rep" || got["001-report.md.server-zen-lan"] != "the report" || len(got) != 3 {
		t.Errorf("the files are %q", got)
	}
}

// TestMergeAddsWhatOnlyTheServerSaid pins the log and the row of a merged round: entries that
// are here already, though written down in another order, are not added, the others follow the
// last number, and a column gets a value only where it had none.
func TestMergeAddsWhatOnlyTheServerSaid(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	id := sentLongAgo(t, s, nil)
	d := testDB(t, s)
	entry := func(seq, round int, text string) db.Event {
		t.Helper()
		e, err := ArrivedEvent(round, seq, text)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	said := func(round int, kind, note string) string {
		return fmt.Sprintf(`{"ts":"2026-01-02T03:04:05Z","round":%d,"direction":"to_planner","kind":%q,"note":%q,"confirmed":false}`, round, kind, note)
	}
	other := `{"kind":"prompt","round":1,"note":"","ts":"2026-01-02T03:04:05Z","confirmed":false,"direction":"to_planner"}`
	model, tier := "sonnet", "standard"
	if err := d.Tx(func(tx *db.Tx) error {
		if err := tx.BindingSave(db.BindingWrite{Binding: db.Binding{ID: id}, Events: []db.Event{
			entry(1, 1, said(1, "prompt", "")), entry(2, 2, said(2, "prompt", "later")),
		}}); err != nil {
			return err
		}
		return tx.RoundTake(id, 1, &db.Round{Outcome: db.OutcomeOpen, Model: &model}, nil)
	}); err != nil {
		t.Fatal(err)
	}
	theirs := "haiku"
	c := oldRound(t, s, id, "01THERE", nil)
	c.Row = &db.Round{Number: 1, Outcome: db.OutcomeReported, Model: &theirs, Tier: &tier}
	c.Events = []json.RawMessage{
		json.RawMessage(other), json.RawMessage(other), json.RawMessage(said(1, "report", "")),
	}
	for range 2 {
		if err := take(s, c); err != nil {
			t.Fatal(err)
		}
	}
	log, err := d.Events(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range log {
		got = append(got, fmt.Sprintf("%d:%d %s", e.Seq, e.Round, e.Kind))
	}
	if want := "1:1 prompt, 2:2 prompt, 3:1 prompt, 4:1 report"; strings.Join(got, ", ") != want {
		t.Errorf("the log is %v, want %s", got, want)
	}
	rounds, err := d.Rounds(id)
	if err != nil || len(rounds) == 0 {
		t.Fatalf("Rounds = %+v, %v", rounds, err)
	}
	if r := rounds[0]; r.Outcome != db.OutcomeReported || *r.Model != "sonnet" || r.Tier == nil || *r.Tier != "standard" {
		t.Errorf("the row is %+v, want its own model, and the outcome and tier of the server's", r)
	}
}

// TestAMergeFillsOnlyWhatThisMachineLeftEmpty pins the columns of a merged round. A round that
// has ended keeps its outcome, and one that is open here ends as the server says. When it began
// and what only this machine can say of it are never the server's.
func TestAMergeFillsOnlyWhatThisMachineLeftEmpty(t *testing.T) {
	t.Parallel()
	text := func(s string) *string { return &s }
	at := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	later, zero, one := at.Add(time.Hour), 0, 1
	server := db.Round{
		Number: 1, StartedAt: later, ClosedAt: &later, Outcome: db.OutcomeReported, NeedsOwner: text("stuck there"), Model: text("haiku"),
		Tier: text("deep"), GateExit: &one, CostBasis: text("priced"), Switches: 3, StartKind: text("local"),
	}
	for name, tc := range map[string]struct{ own, want db.Round }{
		"open and empty": {
			db.Round{StartedAt: at, Outcome: db.OutcomeOpen},
			db.Round{StartedAt: at, Outcome: db.OutcomeReported, ClosedAt: &later, Model: text("haiku"), Tier: text("deep"), GateExit: &one, CostBasis: text("priced")},
		},
		"ended, with words of its own": {
			db.Round{StartedAt: at, Outcome: db.OutcomeHalted, NeedsOwner: text("stuck"), Model: text("sonnet"), GateExit: &zero, CostBasis: text(""), Switches: 1, StartKind: text("here")},
			db.Round{StartedAt: at, Outcome: db.OutcomeHalted, NeedsOwner: text("stuck"), ClosedAt: &later, Model: text("sonnet"), Tier: text("deep"), GateExit: &zero, CostBasis: text("priced"), Switches: 1, StartKind: text("here")},
		},
	} {
		s := newStore(t)
		id := sentLongAgo(t, s, nil)
		tc.own.Number = 1
		if err := testDB(t, s).Tx(func(tx *db.Tx) error { return tx.RoundTake(id, 1, &tc.own, nil) }); err != nil {
			t.Fatal(err)
		}
		c := oldRound(t, s, id, "01THERE", nil)
		c.Row = &server
		for range 2 {
			if err := take(s, c); err != nil {
				t.Fatal(err)
			}
		}
		tc.want.BindingID, tc.want.Number, tc.want.Actor = id, 1, "builder"
		want, err := json.Marshal(tc.want)
		if err != nil {
			t.Fatal(err)
		}
		if got := rowOne(t, s, id); got != string(want) {
			t.Errorf("%s: the row is\n%s\nwant\n%s", name, got, want)
		}
	}
}

// TestAnEntryAddedToTheEndDoesNotChangeALaterRoundsBuilder pins that the builder of a round is
// what the newest round up to it named, where an old round's entries were added to the log.
func TestAnEntryAddedToTheEndDoesNotChangeALaterRoundsBuilder(t *testing.T) {
	t.Parallel()
	events := []LogEntry{
		{Round: 2, Kind: KindPick, Note: "picked claude/anthropic/sonnet on host1: spawn"},
		{Round: 1, Kind: KindPick, Note: "picked agy/google/gemini-3.8-flash-high on host1: spawn"},
	}
	for n, want := range map[int]string{1: "agy/google/gemini-3.8-flash-high", 2: "claude/anthropic/sonnet", 3: "claude/anthropic/sonnet"} {
		if tok, _, ok := candidateForRound(events, n, Binding{}); !ok || tok != want {
			t.Errorf("round %d was built by %q, %v, want %s", n, tok, ok, want)
		}
	}
}

func TestWithin(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	// The first look at it ends in the middle of the needle.
	look := 2*len("needle") + 1<<20
	long := strings.Repeat("a", look-3) + "needle" + strings.Repeat("b", 1<<20)
	c := oldRound(t, s, "", "01THERE", nil)
	c.RecordID = sentLongAgo(t, s, nil)
	row := func(body string) db.RoundFile {
		f := arrive(t, s, body)
		f.Name = "001-" + f.Hash[:8]
		return f
	}
	whole := row(long)
	c.Files = []db.RoundFile{whole}
	parts := map[string]bool{"needle": true, "needlf": false, long[:9]: true, long[len(long)-9:]: true, "": true, strings.Repeat("b", 1<<20+1): false}
	files := map[string]db.RoundFile{}
	for body := range parts {
		files[body] = row(body)
		c.Files = append(c.Files, files[body])
	}
	if err := take(s, c); err != nil {
		t.Fatal(err)
	}
	var kept func(long, short db.RoundFile) (bool, error)
	if err := s.WithLock(func(tx *Tx) error {
		saved, err := tx.files()
		kept = func(long, short db.RoundFile) (bool, error) { return within(saved, long, short) }
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for body, want := range parts {
		if got, err := kept(whole, files[body]); err != nil || got != want {
			t.Errorf("%d bytes %.10q are within = %v, %v, want %v", len(body), body, got, err, want)
		}
	}
	if got, err := kept(whole, whole); err != nil || got {
		t.Errorf("a file is within one of its size: %v, %v", got, err)
	}
	if _, err := kept(db.RoundFile{Hash: hashOf("nowhere"), Bytes: 9}, whole); err == nil {
		t.Error("a file that is not here was compared")
	}
	if _, err := kept(whole, db.RoundFile{Hash: hashOf("nowhere"), Bytes: 9}); err == nil {
		t.Error("a file was compared with one that is not here")
	}

	for body, want := range map[string]bool{long[:2<<20]: true, long[:9]: true, "ab": false, long[1:]: false, "": true} {
		if got, err := begins(strings.NewReader(long), strings.NewReader(body)); err != nil || got != want {
			t.Errorf("the long one begins with %d bytes = %v, %v, want %v", len(body), got, err, want)
		}
	}
	if _, err := begins(strings.NewReader("a"), strings.NewReader("ab")); err == nil {
		t.Error("a file that ends too soon was compared")
	}
}

// TestMergeKeepsTheServersFileWhenThisMachinesIsDamaged pins that a file here that cannot be
// read holds up nothing: the server's is kept beside it.
func TestMergeKeepsTheServersFileWhenThisMachinesIsDamaged(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	id := sentLongAgo(t, s, nil)
	d := testDB(t, s)
	if err := d.Tx(func(tx *db.Tx) error {
		_, err := tx.RoundFilePut(id, db.RoundFile{Name: "001-report.md", Round: 1, Hash: hashOf("lost"), Bytes: 4})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := take(s, oldRound(t, s, id, "01THERE", map[string]string{"001-report.md": "theirs"})); err != nil {
		t.Fatal(err)
	}
	files, err := s.SavedFiles(id)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range files {
		got[f.Name] = f.Hash
	}
	if got["001-report.md"] != hashOf("lost") || got["001-report.md.server-zen-lan"] != hashOf("theirs") {
		t.Errorf("the files are %v", got)
	}
}

// TestAMergedRoundIsToldOnce: the files, the entries and the columns that a merge adds are one
// piece of news of this machine's own round, and the same merge once more is none.
func TestAMergedRoundIsToldOnce(t *testing.T) {
	s, b := sentRound(t)
	b.Round = 2
	save(t, s, b)
	write(t, s.ReportPath("webshop", 1), "the rep")
	id, err := s.RecordID("webshop")
	if err != nil {
		t.Fatal(err)
	}
	tier := "standard"
	c := oldRound(t, s, id, "01THERE", map[string]string{"001-report.md": "the report", "001-builder.log": "log"})
	c.Row = &db.Round{Number: 1, Outcome: db.OutcomeReported, Tier: &tier}
	c.Events = []json.RawMessage{json.RawMessage(`{"ts":"2026-01-02T03:04:05Z","round":1,"direction":"to_planner","kind":"report","confirmed":true}`)}
	for range 2 {
		if err := take(s, c); err != nil {
			t.Fatal(err)
		}
		wantToldRounds(t, s, "the merge", "started", "finished", "later")
	}
}

// TestAnOutcomeThatIsNoneFillsNothing pins that a round's row takes no word relevo does not know.
func TestAnOutcomeThatIsNoneFillsNothing(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	c := oldRound(t, s, sentLongAgo(t, s, nil), "01THERE", nil)
	c.Row = &db.Round{Number: 1, Outcome: db.OutcomeReported}
	if err := take(s, c); err != nil {
		t.Fatal(err)
	}
	c.Row.Outcome = "vanished"
	if err := take(s, c); err == nil {
		t.Error("the outcome was taken")
	}
}

// TestTwoCollectorsMakeOneBinding has a second collector come to the binding that the first
// one made a moment ago. It stays as it is, under its first name.
func TestTwoCollectorsMakeOneBinding(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	b := Binding{RecordID: KeptID("01THEIRS", testDB(t, s).Machine()), Name: "api", CWD: t.TempDir(), Round: 1, State: StateDone, Link: &RemoteLink{ID: "01THEIRS"}}
	for _, round := range []int{1, 9} {
		b.Round = round
		if err := s.WithLock(func(tx *Tx) error { return tx.SaveRemoved(b, "zen") }); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.Copy(KeptID("01THEIRS", testDB(t, s).Machine())); err != nil || got.Binding.Name != "api" || got.Binding.Round != 1 {
		t.Errorf("the binding is %+v, %v, want the first one", got.Binding, err)
	}

	save(t, s, Binding{Name: "live", CWD: t.TempDir(), Round: 1, State: StateActive})
	live, err := s.RecordID("live")
	if err != nil {
		t.Fatal(err)
	}
	b.RecordID = live
	if err := s.WithLock(func(tx *Tx) error { return tx.SaveRemoved(b, "zen") }); err == nil {
		t.Error("a binding that is here for something else passes for the one that was to be made")
	}
}

// rowOne is the row of round 1 of a binding, as text.
func rowOne(t *testing.T, s *Store, recordID string) string {
	t.Helper()
	rounds, err := testDB(t, s).Rounds(recordID)
	if err != nil || len(rounds) == 0 || rounds[0].Number != 1 {
		t.Fatalf("Rounds = %+v, %v, want round 1", rounds, err)
	}
	text, err := json.Marshal(rounds[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// TestAMergedRowOutlivesTheNextSaves merges a round into a live binding and then saves the
// binding in each way that has the rows of older rounds computed again. The row stays what the
// merge made of it, whether this machine had words of the round or only the server did, and a
// save that changes no file or entry of the round tells nothing of it.
func TestAMergedRowOutlivesTheNextSaves(t *testing.T) {
	t.Parallel()
	saves := map[string]func(t *testing.T, s *Store, b Binding){
		"another builder": func(t *testing.T, s *Store, b Binding) {
			b.BuilderCandidate = "codex/openai/gpt"
			save(t, s, b)
		},
		"another mode": func(t *testing.T, s *Store, b Binding) {
			b.Builder.Mode = "" // one that ran here either way
			save(t, s, b)
		},
		"a switch in the open round": func(t *testing.T, s *Store, _ Binding) {
			if err := s.AppendLog("webshop", LogEntry{Round: 2, Direction: DirToMasterMind, Kind: KindSwitch, Note: "switched claude/anthropic/opus -> codex/openai/gpt"}); err != nil {
				t.Fatal(err)
			}
		},
		"a late file, and off the list": func(t *testing.T, s *Store, _ Binding) {
			write(t, s.CheckLogPath("webshop", 1, 1), "late")
			if err := s.Delete("webshop"); err != nil {
				t.Fatal(err)
			}
		},
	}
	at := func(hour int) time.Time { return time.Date(2026, 1, 2, hour, 0, 0, 0, time.UTC) }
	entry := func(e LogEntry) json.RawMessage {
		e.Round, e.Direction = 1, DirToMasterMind
		text, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	in := func(n int64) *usage.Usage { return &usage.Usage{Tokens: usage.Tokens{In: n}} }
	text := func(s string) *string { return &s }
	tokens := int64(107)
	closed := at(3)
	for name, change := range saves {
		for _, mine := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, own words %t", name, mine), func(t *testing.T) {
				t.Parallel()
				s := newStore(t)
				b := newBinding("webshop", t.TempDir())
				b.Round, b.Builder.Mode, b.Builder.Server, b.BuilderCandidate = 2, ModeRemote, "zen", "claude/anthropic/opus"
				if name == "another mode" {
					b.Builder.Mode, b.Builder.Server = ModeHeadless, ""
				}
				entries := []LogEntry{{TS: at(5), Round: 2, Direction: DirToBuilder, Kind: KindPrompt}}
				if mine {
					entries = append(entries,
						LogEntry{TS: at(0), Round: 1, Direction: DirToBuilder, Kind: KindPrompt},
						LogEntry{TS: at(1), Round: 1, Direction: DirToMasterMind, Kind: KindReport, Outcome: "done", Usage: in(5)})
				}
				if err := s.WithLock(func(tx *Tx) error { return tx.SaveWithLog(b, entries...) }); err != nil {
					t.Fatal(err)
				}
				id, err := s.RecordID("webshop")
				if err != nil {
					t.Fatal(err)
				}
				c := oldRound(t, s, id, "01THERE", map[string]string{"001-done": ""})
				c.Row = &db.Round{
					Number: 1, StartedAt: at(0), ClosedAt: &closed, Outcome: db.OutcomeReported, Actor: "reviewer", Candidate: text("agy/google/gemini"),
					Tier: text("deep"), GateResult: text("pass"), InTokens: &tokens, ReportOutcome: text("partial"), Switches: 3, StartKind: text("local"),
				}
				c.Events = []json.RawMessage{
					entry(LogEntry{TS: at(2), Kind: KindSwitch, Note: "switched agy/google/gemini -> claude/anthropic/haiku", Usage: in(100)}),
					entry(LogEntry{TS: at(3), Kind: KindReport, Outcome: "partial", Usage: in(7)}),
				}
				if err := take(s, c); err != nil {
					t.Fatal(err)
				}
				merged, told := rowOne(t, s, id), toldRounds(t, s)
				for _, want := range []string{`"Tier":"deep"`, `"GateResult":"pass"`, map[bool]string{true: `"InTokens":5,`, false: `"InTokens":107,`}[mine]} {
					if !strings.Contains(merged, want) {
						t.Errorf("the merged row is %s, want %s in it", merged, want)
					}
				}
				if b, err = s.Load("webshop"); err != nil {
					t.Fatal(err)
				}
				change(t, s, b)
				if got := rowOne(t, s, id); got != merged {
					t.Errorf("the row was\n%s\nand is\n%s", merged, got)
				}
				if now := toldRounds(t, s); !strings.HasSuffix(name, "off the list") && !slices.Equal(now, told) {
					t.Errorf("the list told %v, and now tells %v", told, now)
				}
			})
		}
	}
}

// TestARowThatOnlyTheServerHadOutlivesTheNextSave collects a new round that began and ended
// while this machine was away: nothing in the log here says what its row does.
func TestARowThatOnlyTheServerHadOutlivesTheNextSave(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	b := newBinding("webshop", t.TempDir())
	b.Round, b.Builder.Mode, b.Builder.Server = 2, ModeRemote, "zen"
	b = save(t, s, b)
	id, err := s.RecordID("webshop")
	if err != nil {
		t.Fatal(err)
	}
	c := oldRound(t, s, id, "01THERE", nil)
	model, tokens := "haiku", int64(7)
	c.Old, c.Row = nil, &db.Round{Number: 1, StartedAt: at0, Outcome: db.OutcomeReported, Model: &model, InTokens: &tokens, Switches: 2}
	if err := take(s, c); err != nil {
		t.Fatal(err)
	}
	taken := rowOne(t, s, id)
	b.BuilderCandidate = "codex/openai/gpt"
	save(t, s, b)
	if row := rowOne(t, s, id); row != taken || !strings.Contains(row, `"InTokens":7,`) {
		t.Errorf("the row was\n%s\nand is\n%s", taken, row)
	}
}

// TestOwnWordsAfterAMergeAreTaken has this machine say more of a round after the server's copy
// was merged into it: its own words are the row's, and the rest stays what the server said.
func TestOwnWordsAfterAMergeAreTaken(t *testing.T) {
	t.Parallel()
	s, b := sentRound(t)
	b.Round = 2
	save(t, s, b)
	id, err := s.RecordID("webshop")
	if err != nil {
		t.Fatal(err)
	}
	c := oldRound(t, s, id, "01THERE", map[string]string{"001-done": ""})
	tier, tokens := "deep", int64(7)
	c.Row = &db.Round{Number: 1, Outcome: db.OutcomeExited, Tier: &tier, InTokens: &tokens}
	if err := take(s, c); err != nil {
		t.Fatal(err)
	}
	if row := rowOne(t, s, id); !strings.Contains(row, `"Outcome":"exited"`) || !strings.Contains(row, `"Tier":"deep"`) {
		t.Errorf("the merged row is %s", row)
	}
	b.BuilderCandidate = "codex/openai/gpt"
	b = save(t, s, b)
	if row := rowOne(t, s, id); !strings.Contains(row, `"Outcome":"exited"`) || !strings.Contains(row, `"Candidate":"builder","Account":null,"Harness":null`) {
		t.Errorf("with the server's done marker and another builder the row is %s, want it ended as the server said, on the one it had", row)
	}
	b.Round, b.State, b.Halt = 1, StateNeedsYou, "stuck"
	save(t, s, b)
	if row := rowOne(t, s, id); strings.Contains(row, `"Outcome":"exited"`) || !strings.Contains(row, `"NeedsOwner":"stuck"`) {
		t.Errorf("once the binding is on it again the row is %s, want it to say how the round stands here", row)
	}
	b.Round, b.State, b.Halt = 2, StateActive, ""
	save(t, s, b)
	if row := rowOne(t, s, id); !strings.Contains(row, `"NeedsOwner":null`) || !strings.Contains(row, `"Tier":"deep"`) {
		t.Errorf("once it went on the row is %s, want it to wait for nobody", row)
	}
	if err := s.AppendLog("webshop", LogEntry{Round: 1, Direction: DirToMasterMind, Kind: KindReport, Usage: &usage.Usage{Tokens: usage.Tokens{In: 5}}}); err != nil {
		t.Fatal(err)
	}
	row := rowOne(t, s, id)
	for _, want := range []string{`"Outcome":"reported"`, `"Tier":"deep"`, `"InTokens":5,`} {
		if !strings.Contains(row, want) {
			t.Errorf("the row is %s, want %s in it", row, want)
		}
	}
}

// TestARoundThatNobodyHasARowOfGetsOne takes a round of which the server gives no row, as a new
// one and as an old one. Without a row the other machines would never be told of it.
func TestARoundThatNobodyHasARowOfGetsOne(t *testing.T) {
	t.Parallel()
	closed := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		old     bool
		events  []json.RawMessage
		files   map[string]string
		outcome string
	}{
		"an old one of which nothing is left": {old: true, outcome: db.OutcomeOpen},
		"a new one of which nothing is left":  {outcome: db.OutcomeOpen},
		"one with a marker":                   {old: true, files: map[string]string{"001-done": ""}, outcome: db.OutcomeDoneNoReport},
		"one with a report": {old: true, outcome: db.OutcomeReported, events: []json.RawMessage{
			json.RawMessage(`{"ts":"2026-01-02T02:00:00Z","round":1,"direction":"to_planner","kind":"report","confirmed":true}`)}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			d := testDB(t, s)
			id := KeptID("01THERE", d.Machine())
			if err := s.WithLock(func(tx *Tx) error {
				return tx.SaveRemoved(Binding{RecordID: id, Name: "api", CWD: t.TempDir(), State: StateDone, Round: 1, Link: &RemoteLink{ID: "01THERE"}}, "zen")
			}); err != nil {
				t.Fatal(err)
			}
			c := oldRound(t, s, id, "01THERE", tc.files)
			c.ClosedAt, c.Events = closed, tc.events
			if !tc.old {
				c.Old = nil
			}
			for range 2 {
				if err := take(s, c); err != nil {
					t.Fatal(err)
				}
			}
			rounds, err := d.Rounds(id)
			if err != nil || len(rounds) != 1 || rounds[0].Outcome != tc.outcome || rounds[0].StartedAt.After(closed) {
				t.Errorf("Rounds = %+v, %v, want one that is %s and began before it closed", rounds, err, tc.outcome)
			}
		})
	}
}
