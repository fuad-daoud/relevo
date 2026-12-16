package relevo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/delivery"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/ingest"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
	"github.com/fuad-daoud/relevo/internal/view"
)

// showFixtureDir is the shared golden fixture ingest's own tests use,
// reused here read-only for the db-backed Show tests (Task 2's plan: seed a
// temp db via ingest.Ingest over it, copying it into a temp dir first, and
// never writing into testdata).
const showFixtureDir = "../ingest/testdata/binding-three-rounds"

// showFixtureBindFiles are the bind.json stand-ins under showFixtureDir
// that belong to other rounds' tests, never copied alongside bind.json.
var showFixtureBindFiles = map[string]bool{
	"bind-legacy.json":   true,
	"bind-round4.json":   true,
	"bind-cwd-gone.json": true,
}

// copyShowFixture copies showFixtureDir into a fresh temp dir so a live
// ingest.DirSource can read it without ever touching testdata.
func copyShowFixture(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	entries, err := os.ReadDir(showFixtureDir)
	if err != nil {
		t.Fatalf("ReadDir fixture: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() || showFixtureBindFiles[e.Name()] {
			continue
		}
		data, err := os.ReadFile(filepath.Join(showFixtureDir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), data, 0o644); err != nil {
			t.Fatalf("write %s: %v", e.Name(), err)
		}
	}
	return dst
}

// seedShowDB ingests the golden fixture (live, from a copy) into a fresh store's
// database, so the binding has history rows and no record.
func seedShowDB(t *testing.T) Runtime {
	t.Helper()
	return seedShowHistory(t, ingest.DirSource(copyShowFixture(t)), showFixtureDir)
}

// seedShowHistory ingests src into a fresh store and keeps the round files in dir
// the way the history does.
func seedShowHistory(t *testing.T, src ingest.Source, dir string) Runtime {
	t.Helper()
	s := storetest.New(t)
	d, err := s.DB()
	if err != nil {
		t.Fatalf("store db: %v", err)
	}
	if _, err := ingest.Ingest(context.Background(), src, d, ingest.Deps{}); err != nil {
		t.Fatalf("Ingest: %v", err)
	}
	seedRoundMirror(t, d, dir)
	return Runtime{Store: s, DB: d}
}

// seedArchivedLog writes the fixture's log.jsonl lines as the record's events,
// the medium the database gives them.
func seedArchivedLog(t *testing.T, d *db.DB, recID string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(showFixtureDir, "log.jsonl"))
	if err != nil {
		t.Fatalf("read fixture log.jsonl: %v", err)
	}
	var evs []db.RecordEvent
	for i, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if line == "" {
			continue
		}
		evs = append(evs, db.RecordEvent{Seq: i + 1, JSON: line})
	}
	if err := d.EventReplaceAll(recID, evs); err != nil {
		t.Fatalf("EventReplaceAll: %v", err)
	}
}

// archiveShowFixture copies the golden fixture into a fresh store's
// "fixture" directory -- writing one file per extra basename -> body -- and
// archives it, so the returned store holds exactly one archived record with
// every NNN-* file of the fixture sealed into it.
func archiveShowFixture(t *testing.T, extra map[string]string) *store.Store {
	t.Helper()
	s := storetest.New(t)
	if err := os.MkdirAll(s.Dir("fixture"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	entries, err := os.ReadDir(showFixtureDir)
	if err != nil {
		t.Fatalf("ReadDir fixture: %v", err)
	}
	// A patch is row-only, so the fixture's own diff and drift become
	// round_file rows rather than files: the archive seals what is on disk, and
	// these two are never there.
	reserved := map[string]int{"001-diff.patch": 1, "002-drift.patch": 2}
	reservedBodies := map[string][]byte{}
	for _, e := range entries {
		if e.IsDir() || showFixtureBindFiles[e.Name()] {
			continue
		}
		data, err := os.ReadFile(filepath.Join(showFixtureDir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		if _, ok := reserved[e.Name()]; ok {
			reservedBodies[e.Name()] = data
			continue
		}
		if err := os.WriteFile(filepath.Join(s.Dir("fixture"), e.Name()), data, 0o644); err != nil {
			t.Fatalf("write %s: %v", e.Name(), err)
		}
	}
	for base, body := range extra {
		if err := os.WriteFile(filepath.Join(s.Dir("fixture"), base), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", base, err)
		}
	}
	bindJSON, err := os.ReadFile(filepath.Join(showFixtureDir, "bind.json"))
	if err != nil {
		t.Fatalf("read fixture bind.json: %v", err)
	}
	sdb, err := s.DB()
	if err != nil {
		t.Fatalf("store db: %v", err)
	}
	recID, err := sdb.RecordPut(db.Record{Name: "fixture", JSON: string(bindJSON)})
	if err != nil {
		t.Fatalf("RecordPut: %v", err)
	}
	seedArchivedLog(t, sdb, recID)
	for base, round := range reserved {
		body, ok := reservedBodies[base]
		if !ok {
			continue
		}
		if err := s.WithLock(func(tx *store.Tx) error {
			return tx.PutRoundFile("fixture", round, filepath.Join(s.Dir("fixture"), base), body)
		}); err != nil {
			t.Fatalf("PutRoundFile %s: %v", base, err)
		}
	}
	if _, err := s.Archive("fixture"); err != nil {
		t.Fatalf("Archive: %v", err)
	}
	archived, err := s.ListArchived()
	if err != nil || len(archived) != 1 {
		t.Fatalf("ListArchived = %+v, %v, want exactly one record", archived, err)
	}
	return s
}

// seedShowArchiveDB archives the golden fixture into a record and ingests it
// as an archive source, so the binding it produces carries ArchivedAt.
func seedShowArchiveDB(t *testing.T) Runtime {
	t.Helper()
	s := archiveShowFixture(t, nil)
	archived, err := s.ListArchived()
	if err != nil || len(archived) != 1 {
		t.Fatalf("ListArchived = %+v, %v, want exactly one record", archived, err)
	}
	return seedShowHistory(t, ingest.ArchivedSource(s, archived[0].RecordID), showFixtureDir)
}

// newShowLiveStore builds a live binding "fixture" holding three rounds: the
// first done (plan, report, diff), the second halted (plan, report, builder
// log, no diff), the third open (plan only). The binding's counter points at
// the open round, so "newest completed" resolves to the halted one -- the
// highest round with a report entry -- not the open one.
func newShowLiveStore(t *testing.T) *store.Store {
	t.Helper()
	s := storetest.New(t)
	b := store.Binding{
		Name:  "fixture",
		CWD:   "/work/show-fixture",
		Round: 3,
		State: store.StateNeedsYou,
	}
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}

	write := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	write(s.PromptPath("fixture", 1), "# Round 1 plan\n")
	write(s.ReportPath("fixture", 1), "# Round 1 report\n")
	if err := s.WithLock(func(tx *store.Tx) error {
		return tx.PutRoundFile("fixture", 1, s.DiffPath("fixture", 1), []byte("diff --git a/x b/x\n"))
	}); err != nil {
		t.Fatalf("PutRoundFile diff: %v", err)
	}
	write(s.PromptPath("fixture", 2), "# Round 2 plan\n")
	write(s.ReportPath("fixture", 2), "# Round 2 report\n")
	write(s.BuilderLogPath("fixture", 2), "round 2 builder log line 1\nround 2 builder log line 2\n")
	write(s.PromptPath("fixture", 3), "# Round 3 plan\n")

	entries := []store.LogEntry{
		{TS: time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC), Round: 1, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true},
		{TS: time.Date(2026, 9, 10, 10, 0, 1, 0, time.UTC), Round: 1, Direction: store.DirToMasterMind, Kind: store.KindReport, Confirmed: true, Outcome: "done"},
		{TS: time.Date(2026, 9, 10, 10, 1, 0, 0, time.UTC), Round: 2, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true},
		{TS: time.Date(2026, 9, 10, 10, 1, 1, 0, time.UTC), Round: 2, Direction: store.DirToMasterMind, Kind: store.KindReport, Confirmed: true, Outcome: "halted"},
		{TS: time.Date(2026, 9, 10, 10, 2, 0, 0, time.UTC), Round: 3, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true},
	}
	for _, e := range entries {
		if err := s.AppendLog("fixture", e); err != nil {
			t.Fatalf("AppendLog: %v", err)
		}
	}
	return s
}

func TestShowLiveDefaultsToNewestCompletedPlan(t *testing.T) {
	t.Parallel()

	rt := Runtime{Store: newShowLiveStore(t)}
	res, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Section: ShowPrompt})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if !res.Live {
		t.Error("Live = false, want true")
	}
	if res.Round != 2 {
		t.Errorf("Round = %d, want 2 (highest round with a report entry)", res.Round)
	}
	if res.Rounds != 3 {
		t.Errorf("Rounds = %d, want 3 (b.Round)", res.Rounds)
	}
	if res.Missing {
		t.Error("Missing = true, want false")
	}
	if res.Text != "# Round 2 plan\n" {
		t.Errorf("Text = %q, want %q", res.Text, "# Round 2 plan\n")
	}
}

func TestShowLiveRoundReport(t *testing.T) {
	t.Parallel()

	rt := Runtime{Store: newShowLiveStore(t)}
	res, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Round: 1, Section: ShowReport})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if res.Round != 1 {
		t.Errorf("Round = %d, want 1", res.Round)
	}
	if res.Text != "# Round 1 report\n" {
		t.Errorf("Text = %q, want %q", res.Text, "# Round 1 report\n")
	}
}

func TestShowLiveMissingDiffIsMissingNotError(t *testing.T) {
	t.Parallel()

	rt := Runtime{Store: newShowLiveStore(t)}
	res, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Round: 2, Section: ShowDiff})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if !res.Missing {
		t.Error("Missing = false, want true (round 2 has no diff file)")
	}
	if res.Text != "" {
		t.Errorf("Text = %q, want empty", res.Text)
	}
}

func TestShowLiveLogFiltersRound(t *testing.T) {
	t.Parallel()

	rt := Runtime{Store: newShowLiveStore(t)}
	res, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Round: 1, Section: ShowLog})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if len(res.Events) != 2 {
		t.Fatalf("len(Events) = %d, want 2", len(res.Events))
	}
	for _, e := range res.Events {
		if e.Round != 1 {
			t.Errorf("Events has round %d, want only round 1", e.Round)
		}
	}
}

func TestShowLiveTranscriptReadsBuilderLog(t *testing.T) {
	t.Parallel()

	rt := Runtime{Store: newShowLiveStore(t)}
	res, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Round: 2, Section: ShowTranscript})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	want := "round 2 builder log line 1\nround 2 builder log line 2\n"
	if res.Text != want {
		t.Errorf("Text = %q, want %q", res.Text, want)
	}
}

// TestShowLiveRoundsIsHighestPlanned pins Task 0(b): for a live binding,
// Rounds must be the highest round number with a plan log entry, not
// b.Round -- b.Round is the *next* round once a round has closed, so a
// binding sitting idle with no plan sent for its next round still reports
// the highest planned round, not the counter.
func TestShowLiveRoundsIsHighestPlanned(t *testing.T) {
	t.Parallel()

	s := storetest.New(t)
	b := store.Binding{
		Name:  "idle",
		CWD:   "/work/idle",
		Round: 4,
		State: store.StateDone,
	}
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := os.WriteFile(s.PromptPath("idle", 3), []byte("# Round 3 plan\n"), 0o644); err != nil {
		t.Fatalf("write plan: %v", err)
	}

	entries := []store.LogEntry{
		{TS: time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC), Round: 1, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true},
		{TS: time.Date(2026, 9, 10, 10, 0, 1, 0, time.UTC), Round: 1, Direction: store.DirToMasterMind, Kind: store.KindReport, Confirmed: true, Outcome: "done"},
		{TS: time.Date(2026, 9, 10, 10, 1, 0, 0, time.UTC), Round: 2, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true},
		{TS: time.Date(2026, 9, 10, 10, 1, 1, 0, time.UTC), Round: 2, Direction: store.DirToMasterMind, Kind: store.KindReport, Confirmed: true, Outcome: "done"},
		{TS: time.Date(2026, 9, 10, 10, 2, 0, 0, time.UTC), Round: 3, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true},
		{TS: time.Date(2026, 9, 10, 10, 2, 1, 0, time.UTC), Round: 3, Direction: store.DirToMasterMind, Kind: store.KindReport, Confirmed: true, Outcome: "done"},
	}
	for _, e := range entries {
		if err := s.AppendLog("idle", e); err != nil {
			t.Fatalf("AppendLog: %v", err)
		}
	}

	rt := Runtime{Store: s}
	res, err := Show(context.Background(), rt, ShowOptions{Name: "idle", Section: ShowPrompt})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if res.Rounds != 3 {
		t.Errorf("Rounds = %d, want 3 (highest round with a plan entry, not b.Round == 4)", res.Rounds)
	}
	if res.Round != 3 {
		t.Errorf("Round = %d, want 3", res.Round)
	}
}

func TestShowLiveNoCompletedRound(t *testing.T) {
	t.Parallel()

	s := storetest.New(t)
	b := store.Binding{
		Name:  "openonly",
		CWD:   "/work/openonly",
		Round: 1,
		State: store.StateActive,
	}
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := os.WriteFile(s.PromptPath("openonly", 1), []byte("# plan\n"), 0o644); err != nil {
		t.Fatalf("write plan: %v", err)
	}
	entry := store.LogEntry{TS: time.Now(), Round: 1, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true}
	if err := s.AppendLog("openonly", entry); err != nil {
		t.Fatalf("AppendLog: %v", err)
	}

	rt := Runtime{Store: s}
	_, err := Show(context.Background(), rt, ShowOptions{Name: "openonly", Section: ShowPrompt})
	if !errors.Is(err, ErrNoCompletedRound) {
		t.Errorf("err = %v, want ErrNoCompletedRound", err)
	}
}

func TestShowDBFallsBackWhenNotLive(t *testing.T) {
	t.Parallel()

	rt := seedShowDB(t)

	res, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Section: ShowPrompt})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if res.Live {
		t.Error("Live = true, want false")
	}
	if res.Round != 3 {
		t.Errorf("Round = %d, want 3 (highest round with outcome != open)", res.Round)
	}
	if res.Rounds != 3 {
		t.Errorf("Rounds = %d, want 3", res.Rounds)
	}
	want := "# Round 3 plan\n\nFixture plan text for round 3.\n"
	if res.Text != want {
		t.Errorf("Text = %q, want %q", res.Text, want)
	}
}

// TestShowDBReportsASectionTheRoundLacksAsMissing pins that a database round
// with no stored artifact for a section answers Missing, not an error and not
// an empty section.
func TestShowDBReportsASectionTheRoundLacksAsMissing(t *testing.T) {
	t.Parallel()

	rt := seedShowDB(t)

	for _, c := range []struct {
		round   int
		section ShowSection
		missing bool
	}{
		{1, ShowDiff, false},
		{1, ShowDrift, true},
		{2, ShowDiff, true},
		{2, ShowDrift, false},
	} {
		res, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Round: c.round, Section: c.section})
		if err != nil {
			t.Fatalf("Show round %d %s: %v", c.round, c.section, err)
		}
		if res.Missing != c.missing {
			t.Errorf("round %d %s: Missing = %v, want %v", c.round, c.section, res.Missing, c.missing)
		}
		if (res.Text == "") != c.missing {
			t.Errorf("round %d %s: Text = %q with Missing %v", c.round, c.section, res.Text, c.missing)
		}
	}
}

// TestShowDBTranscriptFromItsFiles covers the two forms the history kept: the text
// as it was rendered, and the stream's lines, rendered now for the round's harness.
func TestShowDBTranscriptFromItsFiles(t *testing.T) {
	t.Parallel()

	rt := seedShowDB(t)

	res, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Round: 2, Section: ShowTranscript})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	want := "round 2 builder log line 1\nround 2 builder log line 2\nround 2 builder log line 3"
	if res.Text != want {
		t.Errorf("Text = %q, want %q", res.Text, want)
	}

	stream, err := os.ReadFile(filepath.Join(showFixtureDir, "001-builder.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	row, _, err := rt.DB.Binding("fixture")
	if err != nil {
		t.Fatal(err)
	}
	rounds, err := rt.DB.Rounds(row.ID)
	if err != nil || rounds[0].Harness == nil {
		t.Fatalf("Rounds = %+v, %v; want a harness on the first", rounds, err)
	}
	rendered := string(renderStream(stream, nil, *rounds[0].Harness))
	if res, err = Show(context.Background(), rt, ShowOptions{Name: "fixture", Round: 1, Section: ShowTranscript}); err != nil {
		t.Fatalf("Show: %v", err)
	}
	if res.Missing || rendered == "" || res.Text != rendered {
		t.Errorf("Missing = %v, Text = %q, want %q", res.Missing, res.Text, rendered)
	}

	// With both, the text is what was shown then.
	saveHistoryFile(t, rt.DB, row.ID, 1, "transcript.txt", []byte("as it was shown"))
	if res, err = Show(context.Background(), rt, ShowOptions{Name: "fixture", Round: 1, Section: ShowTranscript}); err != nil {
		t.Fatalf("Show: %v", err)
	}
	if res.Text != "as it was shown" {
		t.Errorf("Text = %q, want the text that was kept", res.Text)
	}
}

// TestShowDBReadsEverySection pins that no section of a binding without a record is
// an error: what the history kept is shown, and the rest is Missing.
func TestShowDBReadsEverySection(t *testing.T) {
	t.Parallel()

	rt := seedShowDB(t)
	row, _, err := rt.DB.Binding("fixture")
	if err != nil {
		t.Fatal(err)
	}
	saveHistoryFile(t, rt.DB, row.ID, 1, "gate.log", []byte("gate output\n"))
	saveHistoryFile(t, rt.DB, row.ID, 1, "0badcafe-findings.md", []byte("findings\n"))
	for section, want := range map[ShowSection]string{
		ShowReport: "", ShowGate: "gate output\n", ShowFindings: "findings\n", ShowOutput: "", ShowArtifacts: "",
	} {
		opts := ShowOptions{Name: "fixture", Round: 1, Section: section, FindingsID: "0badcafe"}
		res, err := Show(context.Background(), rt, opts)
		if err != nil {
			t.Errorf("%s: %v", section, err)
			continue
		}
		if section == ShowReport {
			body, rerr := os.ReadFile(filepath.Join(showFixtureDir, "001-report.md"))
			if rerr != nil {
				t.Fatal(rerr)
			}
			want = string(body)
		}
		if res.Text != want || res.Missing != (want == "") {
			t.Errorf("%s: Text = %q, Missing = %v; want %q", section, res.Text, res.Missing, want)
		}
	}
}

// TestShowDBSkipsOpenRoundForNewestCompleted pins the db-path completion
// rule -- "the highest round with outcome != open" -- against a binding
// whose highest round is still open: that round's own plan/log entries make
// it the numerically newest round, but with no report, no exit and an
// active state it derives to OutcomeOpen (internal/ingest/outcome.go), so
// the newest *completed* round resolves to the earlier round with a report.
func TestShowDBSkipsOpenRoundForNewestCompleted(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	bind := `{
  "name": "openhead",
  "cwd": "/work/openhead",
  "round": 2,
  "state": "active",
  "created_at": "2026-09-10T10:00:00.000Z"
}`
	log := `{"ts":"2026-09-10T10:00:00.000Z","round":1,"direction":"to_builder","kind":"plan","confirmed":true}
{"ts":"2026-09-10T10:00:01.000Z","round":1,"direction":"to_planner","kind":"report","confirmed":true,"outcome":"done"}
{"ts":"2026-09-10T10:01:00.000Z","round":2,"direction":"to_builder","kind":"plan","confirmed":true}
`
	if err := os.WriteFile(filepath.Join(dir, "bind.json"), []byte(bind), 0o644); err != nil {
		t.Fatalf("write bind.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "log.jsonl"), []byte(log), 0o644); err != nil {
		t.Fatalf("write log.jsonl: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "001-plan.md"), []byte("# round 1 plan\n"), 0o644); err != nil {
		t.Fatalf("write 001-plan.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "001-report.md"), []byte("# round 1 report\n"), 0o644); err != nil {
		t.Fatalf("write 001-report.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "002-plan.md"), []byte("# round 2 plan\n"), 0o644); err != nil {
		t.Fatalf("write 002-plan.md: %v", err)
	}

	rt := seedShowHistory(t, ingest.DirSource(dir), dir)
	res, err := Show(context.Background(), rt, ShowOptions{Name: "openhead", Section: ShowPrompt})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if res.Round != 1 {
		t.Errorf("Round = %d, want 1 (round 2 is still open)", res.Round)
	}
	if res.Text != "# round 1 plan\n" {
		t.Errorf("Text = %q, want %q", res.Text, "# round 1 plan\n")
	}
}

func TestShowDBLogFromEvents(t *testing.T) {
	t.Parallel()

	rt := seedShowDB(t)

	res, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Round: 1, Section: ShowLog})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if len(res.Events) != 4 {
		t.Fatalf("len(Events) = %d, want 4 (pick, plan, diff, report)", len(res.Events))
	}
	for _, e := range res.Events {
		if e.Round != 1 {
			t.Errorf("Events has round %d, want only round 1", e.Round)
		}
	}
	if res.Events[3].Kind != store.KindReport || res.Events[3].Outcome != "done" {
		t.Errorf("Events[3] = %+v, want the round-1 report entry (outcome done)", res.Events[3])
	}
}

func TestShowDBArchivedHeaderFacts(t *testing.T) {
	t.Parallel()

	rt := seedShowArchiveDB(t)

	res, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Section: ShowPrompt})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if !res.Archived {
		t.Error("Archived = false, want true")
	}
	if res.ArchivedAt.IsZero() {
		t.Error("ArchivedAt is zero, want the archived record's stamp")
	}
}

func TestShowRoundOutOfRange(t *testing.T) {
	t.Parallel()

	rt := seedShowDB(t)

	_, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Round: 99, Section: ShowPrompt})
	if err == nil {
		t.Fatal("Show: want an error for a round out of range")
	}
	want := "round 99: binding has 3 rounds"
	if err.Error() != want {
		t.Errorf("err = %q, want %q", err.Error(), want)
	}
}

func TestShowUnknownBinding(t *testing.T) {
	t.Parallel()

	rt := Runtime{Store: storetest.New(t)}

	_, err := Show(context.Background(), rt, ShowOptions{Name: "nope", Section: ShowPrompt})
	if err == nil {
		t.Fatal("Show: want an error for an unknown binding")
	}
	if !errors.Is(err, store.ErrNotFound) {
		t.Errorf("err = %v, want it to wrap store.ErrNotFound", err)
	}
}

// TestShowArchivedReadsSealedRoundFiles pins Show's archived step: an archived
// binding is answered from its sealed round files and its record's log, with
// no mirror at all. Mutation: drop Show's archived step and Show returns
// not-found (DB is nil).
func TestShowArchivedReadsSealedRoundFiles(t *testing.T) {
	t.Parallel()

	s := archiveShowFixture(t, map[string]string{"001-gate.log": "gate output\n"})
	rt := Runtime{Store: s}

	// Every expected text is the fixture file's own bytes.
	fixture := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(showFixtureDir, name))
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		return string(data)
	}

	cases := []struct {
		name    string
		round   int
		section ShowSection
		want    string
		missing bool
	}{
		{name: "plan round 1", round: 1, section: ShowPrompt, want: fixture("001-plan.md")},
		{name: "report round 2", round: 2, section: ShowReport, want: fixture("002-report.md")},
		{name: "diff round 1", round: 1, section: ShowDiff, want: fixture("001-diff.patch")},
		{name: "drift round 2", round: 2, section: ShowDrift, want: fixture("002-drift.patch")},
		{name: "transcript round 2", round: 2, section: ShowTranscript, want: fixture("002-builder.log")},
		{name: "gate round 1", round: 1, section: ShowGate, want: "gate output\n"},
		{name: "diff round 2 is missing", round: 2, section: ShowDiff, want: "", missing: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Round: tc.round, Section: tc.section})
			if err != nil {
				t.Fatalf("Show: %v", err)
			}
			if res.Text != tc.want {
				t.Errorf("Text = %q, want %q", res.Text, tc.want)
			}
			if res.Missing != tc.missing {
				t.Errorf("Missing = %v, want %v", res.Missing, tc.missing)
			}
			if res.Live {
				t.Error("Live = true, want false")
			}
			if !res.Archived {
				t.Error("Archived = false, want true")
			}
			if res.ArchivedAt.IsZero() {
				t.Error("ArchivedAt is zero, want the record's stamp")
			}
		})
	}

	res, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Round: 1, Section: ShowLog})
	if err != nil {
		t.Fatalf("Show log: %v", err)
	}
	if len(res.Events) == 0 {
		t.Fatal("len(Events) = 0, want at least one round-1 event")
	}
	for _, e := range res.Events {
		if e.Round != 1 {
			t.Errorf("Events has round %d, want only round 1", e.Round)
		}
	}
	if res.Live || !res.Archived || res.ArchivedAt.IsZero() {
		t.Errorf("log result Live = %v, Archived = %v, ArchivedAt = %v, want false, true, non-zero",
			res.Live, res.Archived, res.ArchivedAt)
	}
}

// TestShowArchivedWinsOverTheMirror pins the precedence of Show's archived
// step over the database: the record's sealed gate log answers where showDB
// on its own reports Missing (it has no gate row).
func TestShowArchivedWinsOverTheMirror(t *testing.T) {
	t.Parallel()

	s := archiveShowFixture(t, map[string]string{"001-gate.log": "gate output\n"})
	archived, err := s.ListArchived()
	if err != nil || len(archived) != 1 {
		t.Fatalf("ListArchived = %+v, %v, want exactly one record", archived, err)
	}

	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if _, err := ingest.Ingest(context.Background(), ingest.ArchivedSource(s, archived[0].RecordID), d, ingest.Deps{}); err != nil {
		t.Fatalf("archive Ingest: %v", err)
	}

	rt := Runtime{Store: s, DB: d}
	res, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Round: 1, Section: ShowGate})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if res.Missing {
		t.Error("Missing = true, want the sealed gate log (showDB alone reports Missing)")
	}
	if res.Text != "gate output\n" {
		t.Errorf("Text = %q, want %q", res.Text, "gate output\n")
	}
}

// TestShowArchivedDefaultsToNewestCompletedRound pins Show's archived step to
// showLive's default-round rule: with no --round, the newest completed round
// is the highest KindReport entry round in the fixture -- not the highest
// planned round.
func TestShowArchivedDefaultsToNewestCompletedRound(t *testing.T) {
	t.Parallel()

	s := archiveShowFixture(t, nil)
	rt := Runtime{Store: s}

	res, err := Show(context.Background(), rt, ShowOptions{Name: "fixture", Section: ShowPrompt})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if res.Round != 2 {
		t.Errorf("Round = %d, want 2 (highest round with a report entry)", res.Round)
	}
	want, err := os.ReadFile(filepath.Join(showFixtureDir, "002-plan.md"))
	if err != nil {
		t.Fatalf("read fixture 002-plan.md: %v", err)
	}
	if res.Text != string(want) {
		t.Errorf("Text = %q, want %q", res.Text, string(want))
	}
}

// seedRoundMirror keeps, under the binding's history id, what the history kept of
// each round in dir: the prompt, report and patches, and the transcript, as the
// stream's lines where there are any and else as the text of the log.
func seedRoundMirror(t *testing.T, d *db.DB, dir string) {
	t.Helper()

	var bind struct {
		Name string `json:"name"`
	}
	bindJSON, err := os.ReadFile(filepath.Join(dir, "bind.json"))
	if err != nil {
		t.Fatalf("read bind.json: %v", err)
	}
	if err := json.Unmarshal(bindJSON, &bind); err != nil {
		t.Fatalf("parse bind.json: %v", err)
	}
	row, found, err := d.Binding(bind.Name)
	if err != nil || !found {
		t.Fatalf("Binding(%s): found=%v err=%v", bind.Name, found, err)
	}
	rounds, err := d.Rounds(row.ID)
	if err != nil {
		t.Fatalf("Rounds: %v", err)
	}

	for _, r := range rounds {
		keep := func(from, to string) bool {
			body, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("%03d-%s", r.Number, from)))
			if os.IsNotExist(err) {
				return false
			}
			if err != nil {
				t.Fatal(err)
			}
			if filepath.Ext(to) == ".txt" {
				body = bytes.TrimSuffix(body, []byte("\n"))
			}
			saveHistoryFile(t, d, row.ID, r.Number, to, body)
			return true
		}
		keep("plan.md", "prompt.md")
		keep("report.md", "report.md")
		keep("diff.patch", "diff.patch")
		keep("drift.patch", "drift.patch")
		if !keep("builder.jsonl", "transcript.jsonl") {
			keep("builder.log", "transcript.txt")
		}
	}
}

// saveHistoryFile saves body as NNN-suffix of the binding with this history id.
func saveHistoryFile(t *testing.T, d *db.DB, id string, round int, suffix string, body []byte) {
	t.Helper()
	files, err := filestore.Open(db.FilesDir(d.Dir()))
	if err != nil {
		t.Fatal(err)
	}
	hash, size, err := files.Put(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Tx(func(tx *db.Tx) error {
		_, err := tx.RoundFilePut(id, db.RoundFile{
			Name: fmt.Sprintf("%03d-%s", round, suffix), Round: round, Hash: hash, Bytes: size, MTime: time.Now(),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// N8: a live round with a stream and no NNN-builder.log renders the stream,
// and the archived variant renders the sealed stream the same way.
func TestShowTranscriptRendersTheStreamWithoutALog(t *testing.T) {
	t.Parallel()

	stream := "live stream line one\nlive stream line two\n"

	t.Run("live", func(t *testing.T) {
		s := storetest.New(t)
		b := store.Binding{Name: "fixture", CWD: "/work/fixture", Round: 1, State: store.StateActive}
		if err := s.Save(b); err != nil {
			t.Fatalf("Save: %v", err)
		}
		entry := store.LogEntry{TS: time.Now(), Round: 1, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true}
		if err := s.AppendLog("fixture", entry); err != nil {
			t.Fatalf("AppendLog: %v", err)
		}
		if err := os.WriteFile(s.BuilderStreamPath("fixture", 1), []byte(stream), 0o644); err != nil {
			t.Fatalf("write stream: %v", err)
		}

		res, err := Show(context.Background(), Runtime{Store: s}, ShowOptions{Name: "fixture", Round: 1, Section: ShowTranscript})
		if err != nil {
			t.Fatalf("Show: %v", err)
		}
		if res.Missing || res.Text != stream {
			t.Errorf("Missing = %v, Text = %q, want the rendered stream %q", res.Missing, res.Text, stream)
		}
	})

	t.Run("archived", func(t *testing.T) {
		s := archiveShowFixture(t, map[string]string{"003-builder.jsonl": stream})
		res, err := Show(context.Background(), Runtime{Store: s}, ShowOptions{Name: "fixture", Round: 3, Section: ShowTranscript})
		if err != nil {
			t.Fatalf("Show: %v", err)
		}
		if res.Missing || res.Text != stream {
			t.Errorf("Missing = %v, Text = %q, want the rendered sealed stream %q", res.Missing, res.Text, stream)
		}
		if !res.Archived {
			t.Error("Archived = false, want true")
		}
	})
}

// TestShowLiveFindingsOnBindingWithNoRounds pins the live path for a consult
// recorded on the binding's current round, which has no plan entry yet, so
// `show --findings <id>` must read it with and without --round.
func TestShowLiveFindingsOnBindingWithNoRounds(t *testing.T) {
	t.Parallel()

	s := storetest.New(t)
	b := store.Binding{
		Name:  "consultonly",
		CWD:   "/work/consultonly",
		Round: 1,
		State: store.StateActive,
	}
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	const id = "abc"
	const want = "# Plan\n\nWrite the plan as findings.\n"
	if err := os.WriteFile(s.FindingsPath("consultonly", 1, id), []byte(want), 0o644); err != nil {
		t.Fatalf("write findings: %v", err)
	}

	rt := Runtime{Store: s}
	for _, round := range []int{1, 0} {
		res, err := Show(context.Background(), rt, ShowOptions{
			Name: "consultonly", Round: round, Section: ShowFindings, FindingsID: id,
		})
		if err != nil {
			t.Fatalf("Show(round %d): %v", round, err)
		}
		if res.Missing {
			t.Errorf("Show(round %d): Missing = true, want the findings text", round)
		}
		if res.Text != want {
			t.Errorf("Show(round %d): Text = %q, want %q", round, res.Text, want)
		}
		if res.Round != 1 {
			t.Errorf("Show(round %d): Round = %d, want 1", round, res.Round)
		}
		if res.Rounds != 0 {
			t.Errorf("Show(round %d): Rounds = %d, want the plan-round count 0", round, res.Rounds)
		}
	}
}

// TestShowLiveFindingsUnknownConsult: no round holds the consult's findings,
// so `show --findings` with no --round reports ErrNoFindings rather than
// scanning into a bound error.
func TestShowLiveFindingsUnknownConsult(t *testing.T) {
	t.Parallel()

	s := storetest.New(t)
	b := store.Binding{
		Name:  "consultonly",
		CWD:   "/work/consultonly",
		Round: 1,
		State: store.StateActive,
	}
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := os.WriteFile(s.FindingsPath("consultonly", 1, "abc"), []byte("# Plan\n"), 0o644); err != nil {
		t.Fatalf("write findings: %v", err)
	}

	rt := Runtime{Store: s}
	_, err := Show(context.Background(), rt, ShowOptions{
		Name: "consultonly", Round: 0, Section: ShowFindings, FindingsID: "zzz",
	})
	if !errors.Is(err, view.ErrNoFindings) {
		t.Fatalf("err = %v, want view.ErrNoFindings", err)
	}
	if !strings.Contains(err.Error(), "zzz") || !strings.Contains(err.Error(), "consultonly") {
		t.Errorf("err = %v, want it to name consult zzz on consultonly", err)
	}
}

// TestShowArchivedFindingsOnBindingWithNoRounds is the archived analogue of
// TestShowLiveFindingsOnBindingWithNoRounds: an archived record whose first
// round has no plan entry still answers a findings read, sealed or scanned.
func TestShowArchivedFindingsOnBindingWithNoRounds(t *testing.T) {
	t.Parallel()

	s := storetest.New(t)
	b := store.Binding{
		Name:  "archivedconsult",
		CWD:   "/work/archivedconsult",
		Round: 1,
		State: store.StateActive,
	}
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	const id = "abc"
	const want = "# Plan\n\nArchived consult findings.\n"
	if err := os.WriteFile(s.FindingsPath("archivedconsult", 1, id), []byte(want), 0o644); err != nil {
		t.Fatalf("write findings: %v", err)
	}
	if _, err := s.Archive("archivedconsult"); err != nil {
		t.Fatalf("Archive: %v", err)
	}

	rt := Runtime{Store: s}
	for _, round := range []int{1, 0} {
		res, err := Show(context.Background(), rt, ShowOptions{
			Name: "archivedconsult", Round: round, Section: ShowFindings, FindingsID: id,
		})
		if err != nil {
			t.Fatalf("Show(round %d): %v", round, err)
		}
		if !res.Archived {
			t.Errorf("Show(round %d): Archived = false, want true", round)
		}
		if res.Missing {
			t.Errorf("Show(round %d): Missing = true, want the findings text", round)
		}
		if res.Text != want {
			t.Errorf("Show(round %d): Text = %q, want %q", round, res.Text, want)
		}
		if res.Round != 1 {
			t.Errorf("Show(round %d): Round = %d, want 1", round, res.Round)
		}
	}
}

// seedShowClaimStore is the routeRuntime seed the two claim tests share: a
// live binding with one pending mastermind-bound report entry and the report
// file the section prints.
func seedShowClaimStore(t *testing.T, rt Runtime) {
	t.Helper()
	seedPending(t, rt, "webshop", testClaimMasterMind, "opencode")
	if err := os.MkdirAll(rt.Store.OutDir("webshop"), 0o755); err != nil {
		t.Fatalf("mkdir out: %v", err)
	}
	if err := os.WriteFile(rt.Store.ReportPath("webshop", 1), []byte("# round 1 report\n"), 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}
}

// TestShowLiveClaimsPendingMasterMindPayload pins the claim rule a plain
// (non-peek) live report read follows: it claims the pending mastermind-bound
// report for the very round it printed, stamped with route "show", and
// discards the pulled text -- the requested section is still what Show
// returns.
func TestShowLiveClaimsPendingMasterMindPayload(t *testing.T) {
	t.Parallel()

	rt := routeRuntime(t)
	seedShowClaimStore(t, rt)

	res, err := Show(context.Background(), rt, ShowOptions{Name: "webshop", Section: ShowReport})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if res.Text != "# round 1 report\n" {
		t.Errorf("Text = %q, want the report section", res.Text)
	}

	// The claim consumed the entry and stamped it with show's route.
	if _, found, err := delivery.Pull(context.Background(), rt.Store, "webshop", "probe"); err != nil || found {
		t.Errorf("Pull after a plain show = found %v, err %v; want nothing pending", found, err)
	}
	entries, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	route := ""
	for _, e := range entries {
		if e.Direction == store.DirToMasterMind && e.Confirmed {
			route = e.Route
		}
	}
	if route != "show" {
		t.Errorf("confirmed route = %q, want %q", route, "show")
	}
}

// TestShowLivePeekLeavesPendingMasterMindPayload pins the --peek contract: a
// peeked live read still prints the section but claims nothing, so the payload
// is left for the route that pushes it.
func TestShowLivePeekLeavesPendingMasterMindPayload(t *testing.T) {
	t.Parallel()

	rt := routeRuntime(t)
	seedShowClaimStore(t, rt)

	res, err := Show(context.Background(), rt, ShowOptions{Name: "webshop", Section: ShowReport, Peek: true})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if res.Text != "# round 1 report\n" {
		t.Errorf("Text = %q, want the report section", res.Text)
	}

	if _, found, err := delivery.Pull(context.Background(), rt.Store, "webshop", "wait"); err != nil || !found {
		t.Errorf("Pull after a peeked show = found %v, err %v; want the payload still pending", found, err)
	}
}

// TestShowDoesNotClaimAdmittedPayload pins the read side of the admitted state:
// an entry a push route already admitted is not claimable, so a plain show
// prints the requested section but claims nothing -- the deliverer's own
// read-back is the only thing that may confirm it.
func TestShowDoesNotClaimAdmittedPayload(t *testing.T) {
	t.Parallel()

	rt := routeRuntime(t)
	seedShowClaimStore(t, rt)
	if err := rt.Store.AdmitIndex("webshop", 0); err != nil {
		t.Fatalf("AdmitIndex: %v", err)
	}

	res, err := Show(context.Background(), rt, ShowOptions{Name: "webshop", Section: ShowReport})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if res.Text != "# round 1 report\n" {
		t.Errorf("Text = %q, want the report section", res.Text)
	}

	if _, found, err := delivery.Pull(context.Background(), rt.Store, "webshop", "probe"); err != nil || found {
		t.Errorf("Pull after an admitted show = found %v, err %v; want nothing claimable", found, err)
	}

	entries, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	for _, e := range entries {
		if e.Direction != store.DirToMasterMind {
			continue
		}
		if e.AdmittedAt == nil {
			t.Error("the entry lost its admit marker")
		}
		if e.Confirmed {
			t.Error("an admitted entry must not be confirmed by a plain show")
		}
	}
}

// claimRoute returns the route of the confirmed mastermind-bound entry of name,
// and whether one exists.
func claimRoute(t *testing.T, rt Runtime, name string) (string, bool) {
	t.Helper()
	entries, err := rt.Store.ReadLog(name)
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	for _, e := range entries {
		if e.Direction == store.DirToMasterMind && e.Confirmed {
			return e.Route, true
		}
	}
	return "", false
}

// TestShowClaimsOnlyTheRoundItPrinted pins the rule from both sides: a report
// read of a round the pending payload is not on claims nothing and leaves the
// payload pending, and a report read of the payload's own round claims it. A
// payload is not the content of some other round's report, so reading that
// report must not consume it.
func TestShowClaimsOnlyTheRoundItPrinted(t *testing.T) {
	t.Parallel()

	rt := routeRuntime(t)
	seedShowClaimStore(t, rt)

	// The read resolves a round with no payload on it: it prints that round's
	// report and claims nothing, leaving the pending payload for its own round.
	if err := os.WriteFile(rt.Store.ReportPath("webshop", 2), []byte("# round 2 report\n"), 0o644); err != nil {
		t.Fatalf("write round 2 report: %v", err)
	}
	if err := rt.Store.AppendLog("webshop", store.LogEntry{
		Round: 2, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true,
	}); err != nil {
		t.Fatalf("AppendLog prompt: %v", err)
	}

	res, err := Show(context.Background(), rt, ShowOptions{Name: "webshop", Round: 2, Section: ShowReport})
	if err != nil {
		t.Fatalf("Show round 2: %v", err)
	}
	if res.Text != "# round 2 report\n" {
		t.Errorf("Text = %q, want round 2's report", res.Text)
	}
	if _, confirmed := claimRoute(t, rt, "webshop"); confirmed {
		t.Error("a report read of round 2 confirmed round 1's pending payload")
	}

	// The payload's own round is what claims it.
	if _, err := Show(context.Background(), rt, ShowOptions{Name: "webshop", Round: 1, Section: ShowReport}); err != nil {
		t.Fatalf("Show round 1: %v", err)
	}
	if route, confirmed := claimRoute(t, rt, "webshop"); !confirmed || route != "show" {
		t.Errorf("confirmed/route = %v/%q, want true/\"show\"", confirmed, route)
	}
}

// TestShowOtherSectionsNeverClaim pins the rest of the rule: every section that
// is not the report or the output prints something the pending report payload
// is not, so each of them leaves it pending.
func TestShowOtherSectionsNeverClaim(t *testing.T) {
	t.Parallel()

	for _, section := range []ShowSection{ShowPrompt, ShowDiff, ShowDrift, ShowLog, ShowTranscript, ShowGate} {
		t.Run(string(section), func(t *testing.T) {
			rt := routeRuntime(t)
			seedShowClaimStore(t, rt)

			// The reads print whatever they can and the payload survives.
			if _, err := Show(context.Background(), rt, ShowOptions{Name: "webshop", Section: section}); err != nil {
				t.Fatalf("Show --%s: %v", section, err)
			}
			if _, confirmed := claimRoute(t, rt, "webshop"); confirmed {
				t.Errorf("show --%s confirmed the pending report payload", section)
			}
			if _, found, err := delivery.Pull(context.Background(), rt.Store, "webshop", "wait"); err != nil || !found {
				t.Errorf("Pull after show --%s = found %v, err %v; want the payload still pending", section, found, err)
			}
		})
	}
}

// seedShowFindingsClaim is the fixture the findings claim tests share: a live
// binding with a findings file on disk for first-round consult abc and a
// pending mastermind-bound findings entry pointing at it -- the shape a
// consult queues (internal/consult/reconcile.go finishConsult), and the
// payload that tells the MasterMind to run exactly this read.
func seedShowFindingsClaim(t *testing.T, rt Runtime) {
	t.Helper()
	if err := rt.Store.Save(store.Binding{
		Name:         "webshop",
		CWD:          "/repo/webshop",
		Round:        1,
		State:        store.StateActive,
		MasterMind:   store.Endpoint{Kind: "opencode", SessionID: "sess"},
		MasterMindID: testClaimMasterMind,
		Builder:      store.Endpoint{Mode: store.ModeHeadless},
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	path := rt.Store.FindingsPath("webshop", 1, "abc")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir findings dir: %v", err)
	}
	if err := os.WriteFile(path, []byte("# review\n\ntwo things to change\n"), 0o644); err != nil {
		t.Fatalf("write findings: %v", err)
	}
	if err := rt.Store.AppendLog("webshop", store.LogEntry{
		Round: 1, Direction: store.DirToMasterMind, Kind: store.KindFindings,
		Payload: "Findings from critic consult abc: relevo show webshop --findings abc",
		Path:    path,
	}); err != nil {
		t.Fatalf("AppendLog findings: %v", err)
	}
}

// TestShowFindingsClaimsPendingFindingsPayload pins the plain (non-peek)
// `show --findings` claim: it prints the consult's findings file, which is
// the very artifact the pending findings entry points at, so it claims that
// entry with route "show". Without the claim the entry stays pending, the
// next wait delivers the same findings a second time, and the statusline
// escalates it to NEEDS YOU after the grace.
func TestShowFindingsClaimsPendingFindingsPayload(t *testing.T) {
	t.Parallel()

	rt := routeRuntime(t)
	seedShowFindingsClaim(t, rt)

	res, err := Show(context.Background(), rt, ShowOptions{
		Name: "webshop", Section: ShowFindings, FindingsID: "abc",
	})
	if err != nil {
		t.Fatalf("Show --findings: %v", err)
	}
	if res.Missing || res.Text != "# review\n\ntwo things to change\n" {
		t.Fatalf("res = %+v, want the findings text", res)
	}

	if route, confirmed := claimRoute(t, rt, "webshop"); !confirmed || route != "show" {
		t.Errorf("confirmed/route = %v/%q, want true/\"show\"", confirmed, route)
	}
	// The second half of the claim: nothing is left for the next wait to redeliver.
	if _, found, err := delivery.Pull(context.Background(), rt.Store, "webshop", "wait"); err != nil || found {
		t.Errorf("Pull after show --findings = found %v, err %v; want the findings already claimed", found, err)
	}
}

// TestShowFindingsPeekLeavesFindingsPending keeps the --peek contract on the
// findings section too: a peeked findings read prints the section and claims
// nothing, so the payload is left for the route that pushes it.
func TestShowFindingsPeekLeavesFindingsPending(t *testing.T) {
	t.Parallel()

	rt := routeRuntime(t)
	seedShowFindingsClaim(t, rt)

	res, err := Show(context.Background(), rt, ShowOptions{
		Name: "webshop", Section: ShowFindings, FindingsID: "abc", Peek: true,
	})
	if err != nil {
		t.Fatalf("Show --findings --peek: %v", err)
	}
	if res.Missing || res.Text != "# review\n\ntwo things to change\n" {
		t.Fatalf("res = %+v, want the findings text", res)
	}

	if _, confirmed := claimRoute(t, rt, "webshop"); confirmed {
		t.Error("a peeked findings read must claim nothing")
	}
	if _, found, err := delivery.Pull(context.Background(), rt.Store, "webshop", "wait"); err != nil || !found {
		t.Errorf("Pull after a peeked findings read = found %v, err %v; want the findings still pending", found, err)
	}
}

// TestShowFindingsClaimsNothingWhenMissing pins the Missing half on the new arm:
// a findings read that printed no content confirms nothing, however it resolved.
// The fixture's findings entry is consult abc's; a read naming another consult
// resolves the same round and finds no file there, so it printed nothing and
// must not consume the entry that sits pending.
func TestShowFindingsClaimsNothingWhenMissing(t *testing.T) {
	t.Parallel()

	rt := routeRuntime(t)
	seedShowFindingsClaim(t, rt)

	res, err := Show(context.Background(), rt, ShowOptions{
		Name: "webshop", Round: 1, Section: ShowFindings, FindingsID: "zzz",
	})
	if err != nil {
		t.Fatalf("Show --findings: %v", err)
	}
	if !res.Missing {
		t.Fatalf("Missing = false, want true for a consult with no findings file")
	}
	if _, confirmed := claimRoute(t, rt, "webshop"); confirmed {
		t.Error("a findings read that printed nothing must claim nothing")
	}
	if _, found, err := delivery.Pull(context.Background(), rt.Store, "webshop", "wait"); err != nil || !found {
		t.Errorf("Pull after a missing findings read = found %v, err %v; want the payload still pending", found, err)
	}
}

// TestShowFailedReadClaimsNothing pins the failed-read half: an out-of-range
// round is an error, and the payload it could not print stays pending for the
// route that pushes it.
func TestShowFailedReadClaimsNothing(t *testing.T) {
	t.Parallel()

	rt := routeRuntime(t)
	seedShowClaimStore(t, rt)

	if _, err := Show(context.Background(), rt, ShowOptions{Name: "webshop", Round: 9, Section: ShowReport}); err == nil {
		t.Fatal("Show on an out-of-range round must be an error")
	}
	if _, confirmed := claimRoute(t, rt, "webshop"); confirmed {
		t.Error("a failed show confirmed the pending payload")
	}
	if _, found, err := delivery.Pull(context.Background(), rt.Store, "webshop", "wait"); err != nil || !found {
		t.Errorf("Pull after a failed show = found %v, err %v; want the payload still pending", found, err)
	}
}

// TestShowMissingReportClaimsNothing pins that a claim needs printed content: a
// report read that found no file resolved Missing, so it confirms nothing.
func TestShowMissingReportClaimsNothing(t *testing.T) {
	t.Parallel()

	rt := routeRuntime(t)
	seedShowClaimStore(t, rt)
	if err := os.Remove(rt.Store.ReportPath("webshop", 1)); err != nil {
		t.Fatalf("remove report: %v", err)
	}

	res, err := Show(context.Background(), rt, ShowOptions{Name: "webshop", Section: ShowReport})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if !res.Missing {
		t.Fatalf("Missing = false, want the absent report to read as Missing (Text %q)", res.Text)
	}
	if _, confirmed := claimRoute(t, rt, "webshop"); confirmed {
		t.Error("a show that printed no report confirmed the pending payload")
	}
}
