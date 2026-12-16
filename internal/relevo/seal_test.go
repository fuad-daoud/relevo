package relevo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/capture"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/delivery"
	"github.com/fuad-daoud/relevo/internal/ingest"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// TestClosedRoundSealsOnceTheNextRoundCloses pins the seal contract: the
// tick that closes round 1 leaves its files alone, and they stay on disk
// while round 1 is the binding's latest closed round -- the mastermind and
// a repair round still read them (D2/A1). Once the round after it closes,
// the following tick saves them and deletes the working copies
// -- and every reader still returns the same content: Show, ReadDiff,
// Pull's PushText and ingest's StoreSource.
func TestClosedRoundSealsOnceTheNextRoundCloses(t *testing.T) {
	t.Parallel()

	rt, b := sentBinding(t)
	scriptRunnerExited(t, rt, b)

	report := []byte("round 1's report\n")
	diff := []byte("diff --git a/x b/x\n--- a/x\n+++ b/x\n")
	logText := []byte("builder output\n")
	for path, body := range map[string][]byte{
		rt.Store.ReportPath("webshop", 1):     report,
		rt.Store.BuilderLogPath("webshop", 1): logText,
	} {
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	// A diff is row-only, so round 1's patch is authored as a round_file row.
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		return tx.PutRoundFile("webshop", 1, rt.Store.DiffPath("webshop", 1), diff)
	}); err != nil {
		t.Fatalf("PutRoundFile diff: %v", err)
	}
	touch(t, rt.Store.DonePath("webshop", 1))

	// With a database of its own the daemon's ingest runs too, beside the seal.
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	rt.DB = d

	// Tick 1 closes round 1. Its files must survive: the round it closes is
	// still the binding's round, so nothing is sealable yet.
	if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
		t.Fatalf("first Tick: %v", err)
	}
	b, err = rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if b.Round != 2 {
		t.Fatalf("round after the close = %d, want 2", b.Round)
	}
	if _, err := os.Stat(rt.Store.ReportPath("webshop", 1)); err != nil {
		t.Fatalf("round 1's files must survive the tick that closed it: %v", err)
	}

	// Tick 2 keeps round 1 on disk: it is now the binding's latest closed
	// round, and the mastermind and a repair round still read its files (D2/A1).
	if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
		t.Fatalf("second Tick: %v", err)
	}
	for _, path := range []string{rt.Store.ReportPath("webshop", 1), rt.Store.PromptPath("webshop", 1)} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s was deleted while it is still the latest closed round (D2): %v", path, err)
		}
	}

	// Advance the binding as though round 2 had also closed: round 1 is two
	// behind now, so nothing keeps it on disk.
	b, err = rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	b.Round = 3
	if err := rt.Store.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Tick 3 seals it: the files are gone from the directory.
	if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
		t.Fatalf("third Tick: %v", err)
	}
	for _, path := range []string{
		rt.Store.PromptPath("webshop", 1),
		rt.Store.ReportPath("webshop", 1),
		rt.Store.DiffPath("webshop", 1),
		rt.Store.BuilderLogPath("webshop", 1),
		rt.Store.DonePath("webshop", 1),
	} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still on disk after the seal", path)
		}
	}

	// -- every reader now answers from the database.

	got, err := rt.Store.ReadFile(rt.Store.ReportPath("webshop", 1))
	if err != nil || !bytes.Equal(got, report) {
		t.Errorf("ReadFile(report) = %q (err %v), want %q", got, err, report)
	}

	// Peek: this read only checks the sealed section; it must not claim the
	// pending payload the pullPending assertion below expects to find.
	res, err := Show(context.Background(), rt, ShowOptions{Name: "webshop", Round: 1, Section: ShowReport, Peek: true})
	if err != nil {
		t.Fatalf("Show: %v", err)
	}
	if res.Missing || res.Text != string(report) {
		t.Errorf("Show(report) = %q (missing %v), want %q", res.Text, res.Missing, report)
	}

	patch, ok, err := capture.ReadDiff(rt.Store, "webshop", 1)
	if err != nil || !ok || !bytes.Equal(patch, diff) {
		t.Errorf("ReadDiff = %q (ok %v, err %v), want %q", patch, ok, err, diff)
	}

	text, found, err := delivery.Pull(context.Background(), rt.Store, "webshop", "wait")
	if err != nil || !found {
		t.Fatalf("pullPending: found=%v err=%v", found, err)
	}
	if !strings.Contains(text, string(report)) {
		t.Errorf("pullPending text does not carry the sealed report: %q", text)
	}

	src := ingest.StoreSource(rt.Store, "webshop")
	rc, size, err := src.Open("001-report.md")
	if err != nil {
		t.Fatalf("StoreSource.Open: %v", err)
	}
	body, err := io.ReadAll(rc)
	if cerr := rc.Close(); cerr != nil {
		t.Fatalf("StoreSource.Close: %v", cerr)
	}
	if err != nil || !bytes.Equal(body, report) {
		t.Errorf("StoreSource.Open(report) = %q (err %v), want %q", body, err, report)
	}
	if size != int64(len(report)) {
		t.Errorf("StoreSource.Open(report) size = %d, want %d", size, len(report))
	}
	names, err := src.List()
	if err != nil || !slices.Contains(names, "001-report.md") {
		t.Errorf("StoreSource.List = %v (err %v), want the sealed 001-report.md", names, err)
	}

	// The archive keeps the sealed files as rows of the archived record.
	if _, err := rt.Store.Archive("webshop"); err != nil {
		t.Fatalf("Archive: %v", err)
	}
	archived, err := rt.Store.ListArchived()
	if err != nil || len(archived) != 1 {
		t.Fatalf("ListArchived = %+v, %v, want exactly one record", archived, err)
	}
	sealed, found, aerr := rt.Store.ArchivedFile(archived[0].RecordID, "001-report.md")
	if aerr != nil || !found || !bytes.Equal(sealed, report) {
		t.Errorf("archived report = %q (%v, ok=%v), want %q", sealed, aerr, found, report)
	}
}

// savedRoundFile is what the index gives for a round file of a live binding, whatever
// is in the binding's directory.
func savedRoundFile(t *testing.T, st *store.Store, binding, name string) []byte {
	t.Helper()
	rec, ok, err := openStoreDB(t, st).RecordGet("", binding)
	if err != nil || !ok {
		t.Fatalf("RecordGet(%s): %v, %v", binding, ok, err)
	}
	body, ok, err := st.ArchivedFile(rec.ID, name)
	if err != nil || !ok {
		t.Fatalf("%s is not saved: %v, %v", name, ok, err)
	}
	return body
}

// TestClosedRoundIsSavedBeforeTheNextStarts pins that the tick that closes a round
// leaves its files saved, with nothing sent since, and that its working copies stay
// for whoever was handed their paths.
func TestClosedRoundIsSavedBeforeTheNextStarts(t *testing.T) {
	t.Parallel()

	rt, b := sentBinding(t)
	scriptRunnerExited(t, rt, b)
	if err := os.WriteFile(rt.Store.ReportPath("webshop", 1), []byte("round 1's report\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	touch(t, rt.Store.DonePath("webshop", 1))
	prompt, err := os.ReadFile(rt.Store.PromptPath("webshop", 1))
	if err != nil {
		t.Fatal(err)
	}

	if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if b, err = rt.Store.Load("webshop"); err != nil || b.Round != 2 {
		t.Fatalf("Round = %d, %v; want the round closed", b.Round, err)
	}
	for path, want := range map[string]string{
		rt.Store.ReportPath("webshop", 1): "round 1's report\n",
		rt.Store.PromptPath("webshop", 1): string(prompt),
		rt.Store.DonePath("webshop", 1):   "",
	} {
		if got := savedRoundFile(t, rt.Store, "webshop", filepath.Base(path)); string(got) != want {
			t.Errorf("%s is saved as %q, want %q", filepath.Base(path), got, want)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("a working copy went with the close: %v", err)
		}
	}
}

// TestSealPassSavesALateFile pins the pass that comes after the close: a file that
// changed in the latest closed round is saved again, and its working copy stays.
func TestSealPassSavesALateFile(t *testing.T) {
	t.Parallel()

	st := storetest.New(t)
	b := store.Binding{Name: "webshop", CWD: "/repo", Round: 2, State: store.StateActive}
	if err := st.Save(b); err != nil {
		t.Fatal(err)
	}
	gate := st.GateLogPath("webshop", 1)
	if err := os.WriteFile(gate, []byte("late\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := st.WithLock(func(tx *store.Tx) error { sealRounds(st, tx, b); return nil }); err != nil {
		t.Fatal(err)
	}
	if got := savedRoundFile(t, st, "webshop", "001-gate.log"); string(got) != "late\n" {
		t.Errorf("saved as %q", got)
	}
	if _, err := os.Stat(gate); err != nil {
		t.Errorf("the working copy is gone: %v", err)
	}
}

// TestTickMigratesAnOldLayoutBinding pins the transition: a binding whose
// runner-output files still sit in the old flat layout has them moved into out/
// by the tick, and the reads answer from the new home.
func TestTickMigratesAnOldLayoutBinding(t *testing.T) {
	t.Parallel()

	rt := newRuntime(t)
	b := store.Binding{
		Name:             "webshop",
		CWD:              "/repo",
		Round:            5,
		State:            store.StateActive,
		Builder:          store.Endpoint{AgentName: "webshop-builder", Kind: "claude", Mode: store.ModeHeadless},
		BuilderCandidate: testAgyRef,
	}
	if err := rt.Store.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	dir := rt.Store.Dir("webshop")
	if err := os.WriteFile(filepath.Join(dir, "005-report.md"), []byte("old report"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "005-done"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "005-reviewer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "005-reviewer", "summary.md"), []byte("old summary"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A prompt and a stream are not runner outputs and stay in the binding dir.
	if err := os.WriteFile(filepath.Join(dir, "005-prompt.md"), []byte("prompt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "005-runner.jsonl"), []byte("stream"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := NewDaemon(rt, time.Second).tickOne(context.Background(), b, 0); err != nil {
		t.Fatalf("tickOne: %v", err)
	}

	out := rt.Store.OutDir("webshop")
	for rel, want := range map[string]string{
		"005-report.md":           "old report",
		"005-reviewer/summary.md": "old summary",
	} {
		got, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(rel)))
		if err != nil || string(got) != want {
			t.Errorf("out/%s = %q, %v; want %q", rel, got, err, want)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "005-report.md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("old report still present after the tick: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "005-reviewer")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("old artifact dir still present after the tick: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "005-runner.jsonl")); err != nil {
		t.Errorf("stream moved out of the binding dir: %v", err)
	}

	got, err := rt.Store.ReadFile(rt.Store.ReportPath("webshop", 5))
	if err != nil || string(got) != "old report" {
		t.Errorf("ReadFile(report) = %q, %v; want the migrated report", got, err)
	}
}

// TestSealPassEmptiesADoneDirOnly pins the last leftover the seal pass clears:
// once a DONE binding's rounds are all sealed and its directory holds nothing
// else, the empty directory goes too. An ACTIVE binding's directory stays, as
// more rounds are coming.
func TestSealPassEmptiesADoneDirOnly(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		state        store.State
		worktreeType string
		wantGone     bool
	}{
		{"done no worktree", store.StateDone, "none", true},
		{"done worktree exists", store.StateDone, "exists", false},
		{"done worktree missing", store.StateDone, "missing", true},
		{"active", store.StateActive, "none", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			st := storetest.At(t, root)
			b := store.Binding{Name: "webshop", CWD: "/repo", Round: 3, State: tc.state}
			switch tc.worktreeType {
			case "exists":
				wt := filepath.Join(t.TempDir(), "wt")
				if err := os.MkdirAll(wt, 0o755); err != nil {
					t.Fatalf("mkdir wt: %v", err)
				}
				b.Worktree = wt
			case "missing":
				b.Worktree = filepath.Join(t.TempDir(), "missing-wt")
			}
			if err := st.Save(b); err != nil {
				t.Fatalf("Save: %v", err)
			}
			if err := st.EnsureOutDir("webshop"); err != nil {
				t.Fatalf("EnsureOutDir: %v", err)
			}
			if err := os.WriteFile(st.ReportPath("webshop", 1), []byte("round 1\n"), 0o644); err != nil {
				t.Fatalf("write round file: %v", err)
			}

			if err := st.WithLock(func(tx *store.Tx) error {
				sealRounds(st, tx, b)
				return nil
			}); err != nil {
				t.Fatalf("sealRounds: %v", err)
			}

			// The round file is sealed either way.
			if _, err := os.Stat(st.ReportPath("webshop", 1)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the round file is still on disk after the seal: %v", err)
			}

			_, err := os.Stat(st.Dir("webshop"))
			gone := errors.Is(err, os.ErrNotExist)
			if gone != tc.wantGone {
				t.Errorf("binding dir gone = %v, want %v (stat err %v)", gone, tc.wantGone, err)
			}
		})
	}
}
