package relevo

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// readerRemoteBinding is remoteBinding with a reader actor, so a closed round
// of it is collected through the artifact routes instead of report and diff.
func readerRemoteBinding(server string) store.Binding {
	b := remoteBinding(server)
	b.Role = "reviewer"
	b.Shape = store.ShapeReader
	return b
}

// oddRel is a name that is ordinary where rounds run, though it would be a path on
// another system.
const oddRel = `site/shot 12:30 a\b.png`

// readerClosedRemote is a remote reader whose round 1 the server reports
// closed: an artifact listing holding the output and two nested files, and a
// download per rel. The log and stream round files answer 404, as they do for
// a reader; callers override roundArtifactsResp to change the listing.
func readerClosedRemote() *fakeRemote {
	return &fakeRemote{
		getBindingResp: remote.BindingView{
			RoundState:    remote.RoundClosed,
			ClosedRound:   1,
			ResultCommit:  "c0ffee",
			Shape:         store.ShapeReader,
			ReportOutcome: "completed",
		},
		roundArtifactsResp: remote.ArtifactList{
			Actor:  "reviewer",
			Output: "findings.md",
			Files: []remote.ArtifactFile{
				{Rel: "findings.md", Size: 13},
				{Rel: "site/index.html", Size: 16},
				{Rel: oddRel, Size: 4},
			},
		},
		roundArtifactFunc: func(_ context.Context, _, _ string, _ int, rel string) (io.ReadCloser, error) {
			switch rel {
			case "findings.md":
				return io.NopCloser(strings.NewReader("the findings\n")), nil
			case "site/index.html":
				return io.NopCloser(strings.NewReader("<html>hi</html>\n")), nil
			case oddRel:
				return io.NopCloser(strings.NewReader("png\n")), nil
			}
			return nil, notFound(rel)
		},
		roundFileFunc: func(_ context.Context, _, _ string, _ int, kind string) (io.ReadCloser, error) {
			return nil, notFound(kind)
		},
	}
}

// TestRemoteReaderCatchUpInstallsArtifacts pins the reader catch-up's fetch
// and install: the output and the nested rel land under NNN-reviewer/,
// and no download temp survives.
func TestRemoteReaderCatchUpInstallsArtifacts(t *testing.T) {
	st := storetest.New(t)
	if err := st.Save(readerRemoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	fr := readerClosedRemote()
	rt := Runtime{Store: st, Remote: fr, Now: func() time.Time { return baseTime }}

	if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	dir := st.ArtifactDir("api", 1, "reviewer")
	for rel, want := range map[string]string{
		"findings.md":     "the findings\n",
		"site/index.html": "<html>hi</html>\n",
		oddRel:            "png\n",
	} {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if string(data) != want {
			t.Errorf("%s = %q, want %q", rel, data, want)
		}
	}
	for _, pattern := range []string{filepath.Join(dir, "*.fetch.*"), filepath.Join(dir, "site", "*.fetch.*")} {
		if left, _ := filepath.Glob(pattern); len(left) != 0 {
			t.Errorf("download temps left behind: %v", left)
		}
	}
	if n := countCalls(fr, "RoundArtifact:"); n != 3 {
		t.Errorf("RoundArtifact calls = %d, want 3", n)
	}
}

// TestRemoteReaderCatchUpRecordsTheOutputReport pins seam 3: the report entry
// points at the output path, carries the view's ReportOutcome because the
// server stripped the block, and no diff entry is written.
func TestRemoteReaderCatchUpRecordsTheOutputReport(t *testing.T) {
	st := storetest.New(t)
	if err := st.Save(readerRemoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	fr := readerClosedRemote()
	rt := Runtime{Store: st, Remote: fr, Now: func() time.Time { return baseTime }}

	if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	entries, err := st.ReadLog("api")
	if err != nil {
		t.Fatal(err)
	}
	var report *store.LogEntry
	for i := range entries {
		if entries[i].Round == 1 && entries[i].Kind == store.KindReport {
			report = &entries[i]
		}
	}
	if report == nil {
		t.Fatalf("no round 1 report entry: %+v", entries)
	}
	if want := st.OutputPath("api", 1, "reviewer", "findings"); report.Path != want {
		t.Errorf("report Path = %q, want the output path %q", report.Path, want)
	}
	if report.Outcome != "completed" {
		t.Errorf("report Outcome = %q, want the view's ReportOutcome", report.Outcome)
	}
	if HasEntry(entries, 1, store.DirToMasterMind, store.KindDiff) {
		t.Errorf("a diff entry was written for a reader round: %+v", entries)
	}
	if n := countCalls(fr, "RoundFile:"); n != 1 {
		t.Errorf("RoundFile calls = %d, want the log only", n)
	}
	if n := countCalls(fr, "RoundArtifacts:"); n != 1 {
		t.Errorf("RoundArtifacts calls = %d, want 1", n)
	}
}

// TestRemoteReaderCatchUpRefusesBadRels pins that a rel the client refuses --
// empty, absolute or a ".." element -- stops the fetch before anything is
// written.
func TestRemoteReaderCatchUpRefusesBadRels(t *testing.T) {
	for _, rel := range []string{"../escape.txt", "/etc/passwd", `a\..\b.txt`, ""} {
		t.Run(rel, func(t *testing.T) {
			st := storetest.New(t)
			if err := st.Save(readerRemoteBinding("zen")); err != nil {
				t.Fatal(err)
			}
			fr := readerClosedRemote()
			fr.roundArtifactsResp = remote.ArtifactList{
				Actor:  "reviewer",
				Output: "findings.md",
				Files:  []remote.ArtifactFile{{Rel: rel, Size: 1}},
			}
			rt := Runtime{Store: st, Remote: fr, Now: func() time.Time { return baseTime }}

			if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
				t.Fatalf("Tick: %v", err)
			}

			if _, err := os.Stat(st.ArtifactDir("api", 1, "reviewer")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the artifact directory exists after refused rel %q (stat err = %v)", rel, err)
			}
			if n := countCalls(fr, "RoundArtifact:"); n != 0 {
				t.Errorf("RoundArtifact calls = %d, want 0", n)
			}
			entries, err := st.ReadLog("api")
			if err != nil {
				t.Fatal(err)
			}
			if HasEntry(entries, 1, store.DirToMasterMind, store.KindReport) {
				t.Errorf("a report entry exists for a refused listing: %+v", entries)
			}
			if n := countCalls(fr, "ConfirmRound:"); n != 0 {
				t.Errorf("ConfirmRound calls = %d, want 0", n)
			}
		})
	}
}

// TestRemoteReaderCatchUpMissingOutputHalts pins the reportless reader close:
// a listing without the output on a round the server did not stop halts with
// the writer's own message.
func TestRemoteReaderCatchUpMissingOutputHalts(t *testing.T) {
	st := storetest.New(t)
	if err := st.Save(readerRemoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	fr := readerClosedRemote()
	fr.roundArtifactsResp.Files = []remote.ArtifactFile{{Rel: "site/index.html", Size: 16}}
	rt := Runtime{Store: st, Remote: fr, Now: func() time.Time { return baseTime }}

	if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	got, err := st.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.StateNeedsYou {
		t.Fatalf("state = %s, want needs_you", got.State)
	}
	if !strings.Contains(got.Halt, "closed round 1 without its findings file") {
		t.Errorf("Halt = %q, want the reader's missing-output text", got.Halt)
	}
}

// TestRemoteReaderCatchUpStoppedRoundCloses pins the stopped reader round: an
// absent output is not a halt, and the stop is recorded on the report entry.
func TestRemoteReaderCatchUpStoppedRoundCloses(t *testing.T) {
	st := storetest.New(t)
	if err := st.Save(readerRemoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	fr := readerClosedRemote()
	fr.getBindingResp.Stopped = "killed"
	fr.roundArtifactsResp.Files = nil
	rt := Runtime{Store: st, Remote: fr, Now: func() time.Time { return baseTime }}

	if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	got, err := st.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	if got.State == store.StateNeedsYou {
		t.Fatalf("a stopped reader round halted: %q", got.Halt)
	}
	if got.Round != 2 {
		t.Errorf("Round = %d, want 2", got.Round)
	}
	entries, err := st.ReadLog("api")
	if err != nil {
		t.Fatal(err)
	}
	if !HasEntry(entries, 1, store.DirToMasterMind, store.KindReport) {
		t.Fatalf("no round 1 report entry: %+v", entries)
	}
	if !HasEntry(entries, 1, store.DirToMasterMind, store.KindStop) {
		t.Errorf("no stop entry for the stopped round: %+v", entries)
	}
}

// TestRemoteReaderCatchUpOverTheCapHalts pins the artifact cap through the wire: of a
// round over policy.artifact_max_mb the report arrives like any other, and the binding
// then asks for a human. The other files are not fetched yet: they would keep the report
// waiting.
func TestRemoteReaderCatchUpOverTheCapHalts(t *testing.T) {
	st := storetest.New(t)
	if err := st.Save(readerRemoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	fr := readerClosedRemote()
	fr.roundArtifactsResp = remote.ArtifactList{
		Actor:  "reviewer",
		Output: "findings.md",
		Files:  []remote.ArtifactFile{{Rel: "findings.md", Size: 13}, {Rel: "big.bin", Size: 3 * (1 << 20)}},
	}
	mb := 1
	rt := Runtime{Store: st, Remote: fr, Policy: policy.Policy{ArtifactMaxMB: &mb}, Now: func() time.Time { return baseTime }}

	if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	got, err := st.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.StateNeedsYou {
		t.Fatalf("state = %s, want needs_you", got.State)
	}
	if !strings.Contains(got.Halt, "artifacts over the cap") {
		t.Errorf("Halt = %q, want the artifact cap reason", got.Halt)
	}
	entries, err := st.ReadLog("api")
	if err != nil {
		t.Fatal(err)
	}
	if got.OwedHalt != nil || !slices.ContainsFunc(entries, func(e store.LogEntry) bool { return e.Kind == store.KindHalt && e.Round == 1 }) {
		t.Errorf("owed = %+v, want the halt in the log of round 1 with the round", got.OwedHalt)
	}
	if n := countCalls(fr, "RoundArtifact:"); n != 1 {
		t.Errorf("RoundArtifact calls = %d, want the output alone: %v", n, fr.calls)
	}
	if body, err := os.ReadFile(st.OutputPath("api", 1, "reviewer", "findings")); err != nil || string(body) != "the findings\n" {
		t.Errorf("output = %q, %v, want the reviewer's", body, err)
	}
	if got.Round != 2 || reportEntryFor(t, rt, "api", 1).Path == "" {
		t.Errorf("round = %d, want the report of round 1 delivered and round 2 next", got.Round)
	}
}

// TestRemoteReaderRoundSealsOnTheNextTick pins that the installed artifacts
// seal like any other round's files: the directory leaves disk and RoundFiles
// still lists the sealed names.
func TestRemoteReaderRoundSealsOnTheNextTick(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t)
	if err := st.Save(readerRemoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	rt := Runtime{Store: st, Remote: readerClosedRemote(), Now: func() time.Time { return baseTime }}

	if err := NewDaemon(rt, time.Second).Tick(ctx); err != nil {
		t.Fatalf("first Tick: %v", err)
	}
	b, err := st.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	// Round 1 is the latest closed round, so nothing seals it yet; advancing
	// the binding past it is what the next round's close would do.
	b.Round = 3
	if err := st.Save(b); err != nil {
		t.Fatal(err)
	}
	if err := NewDaemon(rt, time.Second).Tick(ctx); err != nil {
		t.Fatalf("second Tick: %v", err)
	}

	if _, err := os.Stat(st.OutputPath("api", 1, "reviewer", "findings")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the output is still on disk after the seal (stat err = %v)", err)
	}
	names, err := st.RoundFiles("api")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"001-reviewer/findings.md", "001-reviewer/site/index.html"} {
		if !slices.Contains(names, want) {
			t.Errorf("RoundFiles = %v, want it to hold %s", names, want)
		}
	}
}

// TestDownloadTempRefusesALinkedDestDir pins downloadTemp's refusal of a
// destination directory planted as a link: nothing is created inside the
// directory the runner named.
func TestDownloadTempRefusesALinkedDestDir(t *testing.T) {
	root := t.TempDir()
	target := t.TempDir()
	dir := filepath.Join(root, "001-reviewer")
	if err := os.Symlink(target, dir); err != nil {
		t.Fatal(err)
	}
	tmp, err := downloadTemp(root, filepath.Join(dir, "findings.md"), io.NopCloser(strings.NewReader("x")))
	if err == nil {
		_ = os.Remove(tmp)
		t.Fatal("downloadTemp wrote through a linked destination directory")
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Errorf("the link target holds %d entries, want none", len(entries))
	}
}

// TestRemoteCatchUpRefusesALinkedArtifactDir pins the artifact directory
// planted as a link: the first listed file's own directory is refused, so
// nothing is installed, nothing is confirmed and no report is filed.
func TestRemoteCatchUpRefusesALinkedArtifactDir(t *testing.T) {
	st := storetest.New(t)
	if err := st.Save(readerRemoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(st.Dir("api"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(st.OutDir("api"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := os.Symlink(target, st.ArtifactDir("api", 1, "reviewer")); err != nil {
		t.Fatal(err)
	}
	fr := readerClosedRemote()
	rt := Runtime{Store: st, Remote: fr, Now: func() time.Time { return baseTime }}

	if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Errorf("the link target holds %d entries, want none", len(entries))
	}
	if n := countCalls(fr, "RoundArtifact:"); n != 1 {
		t.Errorf("RoundArtifact calls = %d, want the first file only", n)
	}
	entries, err := st.ReadLog("api")
	if err != nil {
		t.Fatal(err)
	}
	if HasEntry(entries, 1, store.DirToMasterMind, store.KindReport) {
		t.Errorf("a report entry exists for a refused artifact directory: %+v", entries)
	}
	if n := countCalls(fr, "ConfirmRound:"); n != 0 {
		t.Errorf("ConfirmRound calls = %d, want 0", n)
	}
	if left, _ := filepath.Glob(filepath.Join(st.Dir("api"), "*", "*.fetch.*")); len(left) != 0 {
		t.Errorf("download temps left behind: %v", left)
	}
}

// TestRemoteCatchUpRefusesALinkedArtifactSubdir pins a link one level below the
// artifact directory: the destination's last component is a link, so it is
// refused and nothing lands in its target.
func TestRemoteCatchUpRefusesALinkedArtifactSubdir(t *testing.T) {
	st := storetest.New(t)
	if err := st.Save(readerRemoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	dir := st.ArtifactDir("api", 1, "reviewer")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(dir, "site")); err != nil {
		t.Fatal(err)
	}
	fr := readerClosedRemote()
	fr.roundArtifactsResp.Files = []remote.ArtifactFile{{Rel: "site/index.html", Size: 16}}
	rt := Runtime{Store: st, Remote: fr, Now: func() time.Time { return baseTime }}

	if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Errorf("the link target holds %d entries, want none", len(entries))
	}
	if n := countCalls(fr, "RoundArtifact:"); n != 1 {
		t.Errorf("RoundArtifact calls = %d, want the first file only", n)
	}
	entries, err := st.ReadLog("api")
	if err != nil {
		t.Fatal(err)
	}
	if HasEntry(entries, 1, store.DirToMasterMind, store.KindReport) {
		t.Errorf("a report entry exists for a refused artifact subdir: %+v", entries)
	}
	if n := countCalls(fr, "ConfirmRound:"); n != 0 {
		t.Errorf("ConfirmRound calls = %d, want 0", n)
	}
	for _, pattern := range []string{filepath.Join(dir, "*.fetch.*"), filepath.Join(dir, "site", "*.fetch.*")} {
		if left, _ := filepath.Glob(pattern); len(left) != 0 {
			t.Errorf("download temps left behind: %v", left)
		}
	}
}

// TestRemoteCatchUpRefusesALinkedArtifactAncestor pins a link above an as-yet
// absent file directory: the destination's own directory does not exist, so
// only the component walk sees the planted link and refuses it.
func TestRemoteCatchUpRefusesALinkedArtifactAncestor(t *testing.T) {
	st := storetest.New(t)
	if err := st.Save(readerRemoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(st.Dir("api"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(st.OutDir("api"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := os.Symlink(target, st.ArtifactDir("api", 1, "reviewer")); err != nil {
		t.Fatal(err)
	}
	fr := readerClosedRemote()
	fr.roundArtifactsResp.Files = []remote.ArtifactFile{{Rel: "site/index.html", Size: 16}}
	rt := Runtime{Store: st, Remote: fr, Now: func() time.Time { return baseTime }}

	if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Errorf("the link target holds %d entries, want none", len(entries))
	}
	if n := countCalls(fr, "RoundArtifact:"); n != 1 {
		t.Errorf("RoundArtifact calls = %d, want the first file only", n)
	}
	entries, err := st.ReadLog("api")
	if err != nil {
		t.Fatal(err)
	}
	if HasEntry(entries, 1, store.DirToMasterMind, store.KindReport) {
		t.Errorf("a report entry exists for a refused artifact ancestor: %+v", entries)
	}
	if n := countCalls(fr, "ConfirmRound:"); n != 0 {
		t.Errorf("ConfirmRound calls = %d, want 0", n)
	}
	if left, _ := filepath.Glob(filepath.Join(st.Dir("api"), "*", "*.fetch.*")); len(left) != 0 {
		t.Errorf("download temps left behind: %v", left)
	}
}

// TestRemoteArtifactOutputRelNamesTheClosePath pins that the rel the server
// lists as a reader's output, joined under the artifact directory the client
// installs into, is the very path the close writes and the prompt names, so
// the two sides cannot drift onto different files.
func TestRemoteArtifactOutputRelNamesTheClosePath(t *testing.T) {
	t.Parallel()

	rt, b := bindReader(t, readerRepo(t))
	rel := OutputFile(rt, b)
	dir := rt.Store.ArtifactDir(b.Name, b.Round, b.WriterRole())
	if got, want := filepath.Join(dir, filepath.FromSlash(rel)), reportPathFor(rt, b); got != want {
		t.Errorf("artifact dir + output rel = %q, want the close path %q", got, want)
	}
}
