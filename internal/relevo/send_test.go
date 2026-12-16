package relevo

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/delivery"
	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/pathscope"
	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

func writePlan(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "plan.md")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write plan: %v", err)
	}
	return path
}

// TestSendLogsThePlan pins the send's log contract: the bind's pick entry
// stays first and the outbound plan lands as a confirmed builder-bound
// prompt entry.
func TestSendLogsThePlan(t *testing.T) {
	t.Parallel()

	rt, _ := seedBound(t)

	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "x"), SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	entries, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	// seedBound's underlying Bind already wrote the builder bind's pick entry.
	if len(entries) != 2 || entries[0].Kind != store.KindPick || entries[1].Kind != store.KindPrompt || entries[1].Direction != store.DirToBuilder {
		t.Fatalf("log = %+v", entries)
	}
	if !entries[1].Confirmed {
		t.Error("an outbound plan is confirmed the moment the process is started")
	}
}

func TestSendCapturesBaselineWithFakeGit(t *testing.T) {
	t.Parallel()

	rt, _ := seedBound(t)
	fg := &fakeGit{snapshotTreeID: "tree-abc123", headCommitID: "head-abc123"}
	rt.Git = fg

	src := writePlan(t, "# test plan")
	res, err := Send(context.Background(), rt, "webshop", src, SendOptions{})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if res.Round != 1 {
		t.Fatalf("round = %d, want 1", res.Round)
	}

	b, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if b.RoundBaselineTree != "tree-abc123" {
		t.Errorf("RoundBaselineTree = %q, want tree-abc123", b.RoundBaselineTree)
	}
	if b.RoundBaselineHead != "head-abc123" {
		t.Errorf("RoundBaselineHead = %q, want head-abc123", b.RoundBaselineHead)
	}
	if fg.snapshotCalls != 1 {
		t.Errorf("snapshotCalls = %d, want 1", fg.snapshotCalls)
	}
	if !b.FinishPending {
		t.Error("FinishPending = false, want true after Send opens a round")
	}
}

func TestSendHeadFailureLeavesTreeAndClearsHead(t *testing.T) {
	t.Parallel()

	rt, _ := seedBound(t)
	rt.Git = &fakeGit{snapshotTreeID: "tree-abc123", headCommitErr: errors.New("unborn HEAD")}

	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "# test plan"), SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	b, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if b.RoundBaselineTree != "tree-abc123" || b.RoundBaselineHead != "" {
		t.Errorf("baseline = (%q, %q), want (tree-abc123, \"\")", b.RoundBaselineTree, b.RoundBaselineHead)
	}
}

func TestSendBaselineFailureTolerated(t *testing.T) {
	t.Parallel()

	rt, _ := seedBound(t)
	fg := &fakeGit{snapshotTreeErr: errors.New("git broken")}
	rt.Git = fg

	src := writePlan(t, "# test plan")
	res, err := Send(context.Background(), rt, "webshop", src, SendOptions{})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if res.Round != 1 {
		t.Fatalf("round = %d, want 1", res.Round)
	}

	b, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if b.RoundBaselineTree != "" {
		t.Errorf("RoundBaselineTree = %q, want empty", b.RoundBaselineTree)
	}

	// Verify plan was still copied and logged
	copied, err := os.ReadFile(rt.Store.PromptPath("webshop", 1))
	if err != nil || string(copied) != "# test plan" {
		t.Fatalf("plan file error: %v, content: %q", err, string(copied))
	}
	log, err := rt.Store.ReadLog("webshop")
	if err != nil || len(log) == 0 || log[len(log)-1].Kind != store.KindPrompt {
		t.Fatalf("expected plan log entry, got %v, err: %v", log, err)
	}
}

// A binding that appears only after the pre-lock load must never be addressed
// with the zero agent's empty pane id.
// TestSendRefusesPaused: a paused binding has no builder to address and its
// worktree is gone; the human resumes it first. No plan is staged.
func TestSendRefusesPaused(t *testing.T) {
	t.Parallel()

	rt := newRuntime(t)

	b := store.Binding{
		Name: "webshop", CWD: "/repo", Worktree: "/wt/webshop", Branch: "relevo/webshop",
		MasterMind: store.Endpoint{SessionID: "sess-architect", Kind: "claude"},
		Builder:    store.Endpoint{Kind: "agy", Mode: store.ModeHeadless},
		Round:      2, State: store.StatePaused,
	}
	if err := rt.Store.Save(b); err != nil {
		t.Fatalf("save paused: %v", err)
	}

	_, err := Send(context.Background(), rt, "webshop", writePlan(t, "do it"), SendOptions{})
	if err == nil {
		t.Fatal("Send on a paused binding must be refused")
	}
	if !strings.Contains(err.Error(), "paused") {
		t.Errorf("err = %q, want it to mention paused", err)
	}
	if entries, _ := rt.Store.ReadLog("webshop"); len(entries) != 0 {
		t.Errorf("no plan may be staged: log = %+v", entries)
	}
	if got := len(runnerOf(t, rt).specs); got != 0 {
		t.Errorf("no process may be started: %d specs", got)
	}
}

func TestSendUnchangedTreeBetweenRounds(t *testing.T) {
	t.Parallel()

	rt, b := seedBound(t)
	b.Round = 2
	b.RoundClosedTree = "tree-1"
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}

	rt.Git = &fakeGit{snapshotTreeID: "tree-1"}

	src := writePlan(t, "plan")
	res, err := Send(context.Background(), rt, "webshop", src, SendOptions{})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if res.Drift != "" {
		t.Errorf("got Drift %q, want empty", res.Drift)
	}

	entries, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Kind == store.KindDrift {
			t.Fatalf("unexpected KindDrift entry: %+v", e)
		}
	}
}

func TestSendChangedTreeBetweenRounds(t *testing.T) {
	t.Parallel()

	rt, b := seedBound(t)
	b.Round = 2
	b.RoundClosedTree = "tree-1"
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}

	rt.Git = &fakeGit{
		snapshotTreeID: "tree-2",
		diffResult: git.Diff{
			Stat:  git.Stat{FilesChanged: 1, Insertions: 5, Deletions: 2},
			Patch: []byte("patch content\n"),
		},
	}

	src := writePlan(t, "plan")
	res, err := Send(context.Background(), rt, "webshop", src, SendOptions{})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if res.Round != 2 {
		t.Fatalf("res.Round = %d, want 2", res.Round)
	}
	if res.Drift == "" {
		t.Fatal("expected non-empty Drift line")
	}

	entries, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatal(err)
	}
	var driftEntries []store.LogEntry
	for _, e := range entries {
		if e.Kind == store.KindDrift {
			driftEntries = append(driftEntries, e)
		}
	}
	if len(driftEntries) != 1 {
		t.Fatalf("got %d KindDrift entries, want 1", len(driftEntries))
	}
	de := driftEntries[0]
	if de.Round != 2 {
		t.Errorf("drift entry Round = %d, want opening round 2", de.Round)
	}
	if !de.Confirmed {
		t.Error("drift entry must have Confirmed == true")
	}
	if de.Direction != store.DirToMasterMind {
		t.Errorf("drift entry Direction = %v, want DirToMasterMind", de.Direction)
	}
	if de.Path == "" {
		t.Fatal("drift entry Path is empty")
	}
	// Drift lives in a round_file row, so the patch is read through the store.
	patch, err := rt.Store.ReadFile(de.Path)
	if err != nil {
		t.Fatalf("read drift patch %s: %v", de.Path, err)
	}
	if string(patch) != "patch content\n" {
		t.Errorf("patch = %q, want %q", string(patch), "patch content\n")
	}
}

// TestSendDriftEntryPinsConfirmedDoesNotShadowPendingReport asserts that
// an unconsumed pending report is still returned by Pull after a Send with drift.
// An unconfirmed drift entry would shadow the report in pendingForMasterMind.
func TestSendDriftEntryPinsConfirmedDoesNotShadowPendingReport(t *testing.T) {
	t.Parallel()

	rt, b := queuedBinding(t) // queues an unconfirmed report for round 1
	b.Round = 2
	b.RoundClosedTree = "tree-1"
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}

	rt.Git = &fakeGit{
		snapshotTreeID: "tree-2",
		diffResult: git.Diff{
			Stat:  git.Stat{FilesChanged: 1, Insertions: 5, Deletions: 2},
			Patch: []byte("patch content\n"),
		},
	}

	src := writePlan(t, "plan round 2")
	res, err := Send(context.Background(), rt, "webshop", src, SendOptions{})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if res.Drift == "" {
		t.Fatal("expected drift to be detected")
	}

	payload, found, err := delivery.Pull(context.Background(), rt.Store, "webshop", "wait")
	if err != nil || !found {
		t.Fatalf("pullPending: found=%v err=%v", found, err)
	}
	if !strings.Contains(payload, "001-report.md") {
		t.Fatalf("pullPending returned payload %q, want pending report", payload)
	}
}

func TestSendRound1NoRoundClosedTreeSilent(t *testing.T) {
	t.Parallel()

	rt, b := seedBound(t)
	if b.RoundClosedTree != "" {
		t.Fatalf("expected round 1 RoundClosedTree to be empty, got %q", b.RoundClosedTree)
	}

	rt.Git = &fakeGit{snapshotTreeID: "tree-1"}

	src := writePlan(t, "plan")
	res, err := Send(context.Background(), rt, "webshop", src, SendOptions{})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if res.Drift != "" {
		t.Errorf("res.Drift = %q, want empty", res.Drift)
	}

	entries, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Kind == store.KindDrift {
			t.Fatalf("unexpected KindDrift entry on round 1: %+v", e)
		}
	}
}

func TestSendSuccessfulSendClearsRoundClosedTree(t *testing.T) {
	t.Parallel()

	rt, b := seedBound(t)
	b.Round = 2
	b.RoundClosedTree = "tree-closed"
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}

	src := writePlan(t, "plan")
	res, err := Send(context.Background(), rt, "webshop", src, SendOptions{})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if res.Round != 2 {
		t.Fatalf("round = %d, want 2", res.Round)
	}

	b, err = rt.Store.Load("webshop")
	if err != nil {
		t.Fatal(err)
	}
	if b.RoundClosedTree != "" {
		t.Errorf("RoundClosedTree = %q, want empty after successful send", b.RoundClosedTree)
	}
}

// TestComposePromptNamesPlanReportAndMarkerInOrder pins the handoff contract:
// the builder is told the plan, the report and the completion marker, in that
// order, and told the marker is its last action.
func TestComposePromptNamesPlanReportAndMarkerInOrder(t *testing.T) {
	t.Parallel()

	b := store.Binding{Name: "webshop", CWD: "/repo/webshop", Round: 3}
	got := composePrompt(Runtime{}, nil, b, "/s/003-plan.md", "/s/003-report.md", "/s/003-done")

	wantOrigin := delivery.OriginLine("webshop", 3, store.DirToBuilder, store.KindPrompt)
	firstLine := strings.SplitN(got, "\n", 2)[0]
	if firstLine != wantOrigin {
		t.Errorf("first line = %q, want origin line %q", firstLine, wantOrigin)
	}
	if !strings.Contains(got, "Your working tree is: /repo/webshop") {
		t.Errorf("prompt must name the working tree (#192), got:\n%s", got)
	}
	if !strings.Contains(got, "create the done marker,\nand do nothing else.") {
		t.Errorf("prompt must state the git-status halt rule, got:\n%s", got)
	}

	plan := strings.Index(got, "/s/003-plan.md")
	report := strings.Index(got, "/s/003-report.md")
	done := strings.Index(got, "/s/003-done")
	if plan < 0 || report < 0 || done < 0 || plan >= report || report >= done {
		t.Fatalf("paths must appear plan < report < marker, got:\n%s", got)
	}
	if !strings.Contains(got, "as the very last thing you do") {
		t.Errorf("prompt must say the marker is the last action, got:\n%s", got)
	}
	if !strings.HasSuffix(got, "Reply here with only the report path.") {
		t.Errorf("prompt must end with the reply instruction, got:\n%s", got)
	}
}

// TestComposePromptNamesTheGateAfterTheRound pins the gate line: a writer
// whose binding carries a gate is told relevo runs that check after the
// round, so it runs only the tests its change touches instead of the full
// suite.
func TestComposePromptNamesTheGateAfterTheRound(t *testing.T) {
	t.Parallel()

	b := store.Binding{Name: "webshop", CWD: "/repo/webshop", Round: 3, Gate: "make check"}
	got := composePrompt(Runtime{}, nil, b, "/s/003-plan.md", "/s/003-report.md", "/s/003-done")

	want := "relevo runs `make check` after this round, outside your shell, so don't run the full suite yourself; run the tests of what you touched."
	if !strings.Contains(got, want) {
		t.Errorf("prompt does not carry the gate line %q:\n%s", want, got)
	}
	if !strings.HasSuffix(got, "Reply here with only the report path.") {
		t.Errorf("the gate line must not move the reply instruction from the end, got:\n%s", got)
	}
}

// TestComposePromptWithoutAGateNamesNoCheck pins the trap: a writer with no
// gate and no chain carries no gate line, so a repo with no check reads no
// promise relevo cannot keep.
func TestComposePromptWithoutAGateNamesNoCheck(t *testing.T) {
	t.Parallel()

	b := store.Binding{Name: "webshop", CWD: "/repo/webshop", Round: 3}
	got := composePrompt(Runtime{}, nil, b, "/s/003-plan.md", "/s/003-report.md", "/s/003-done")

	if strings.Contains(got, "relevo runs `") {
		t.Errorf("a gateless prompt must carry no gate line, got:\n%s", got)
	}
}

// TestComposePromptReaderNamesTheOutputFile pins the reader handoff: it names
// the actor's output file and carries no artifact-directory sentence, because
// the actor writes nothing else in the repository. The prompt orders the reader
// to write that file in full -- it is the artifact, kept verbatim -- and demotes
// the final message to the short close, so a runner that only answers in chat
// is a fallback the close can see rather than a silent success.
func TestComposePromptReaderNamesTheOutputFile(t *testing.T) {
	t.Parallel()

	st := storetest.New(t)
	rt := Runtime{Store: st}
	b := store.Binding{Name: "reader-bind", CWD: "/repo", Round: 1, Shape: store.ShapeReader, Role: "reviewer"}

	got := composePrompt(rt, nil, b, "/s/001-prompt.md", "/s/001-report.md", "/s/001-done")

	if strings.Contains(got, "Write every file you produce") {
		t.Errorf("reader prompt still asks the runner to write an artifact directory:\n%s", got)
	}
	output := st.OutputPath("reader-bind", 1, "reviewer", "findings")
	writeOrder := "Write your findings to " + output + ", in full and finished"
	if !strings.Contains(got, writeOrder) {
		t.Errorf("reader prompt must order the runner to write %s:\n%s", output, got)
	}
	if strings.Contains(got, "Your final message is your findings") {
		t.Errorf("reader prompt still makes the final message the whole deliverable:\n%s", got)
	}
	if !strings.Contains(got, "Your final message is then only the short close") {
		t.Errorf("reader prompt must keep the final message as the short close:\n%s", got)
	}
	// The write is ordered before the close, and the close before the block it
	// ends with: deleting the path sentence breaks both orderings.
	writeAt := strings.Index(got, writeOrder)
	closeAt := strings.Index(got, "only the short close")
	blockAt := strings.Index(got, "it ends with this block")
	if writeAt >= closeAt || closeAt >= blockAt {
		t.Errorf("reader prompt order is write(%d) then close(%d) then block(%d):\n%s",
			writeAt, closeAt, blockAt, got)
	}
}

// TestComposePromptReaderPutsTheBlockMessageLast pins the reader handoff's
// ending: the block-bearing message is the last text the runner writes and the
// done marker is its final action, with nothing written after it, so the
// summary the close reads is the block message itself.
func TestComposePromptReaderPutsTheBlockMessageLast(t *testing.T) {
	t.Parallel()

	st := storetest.New(t)
	rt := Runtime{Store: st}
	b := store.Binding{Name: "reader-bind", CWD: "/repo", Round: 1, Shape: store.ShapeReader, Role: "reviewer"}

	got := composePrompt(rt, nil, b, "/s/001-prompt.md", "/s/001-report.md", "/s/001-done")

	for _, want := range []string{
		"must be the last text you write",
		"your final action",
		"with nothing written after the marker",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("reader prompt does not carry %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "comes after it") || strings.Contains(got, "Your final message comes after") {
		t.Errorf("reader prompt still says the final message comes after the marker:\n%s", got)
	}
}

// TestChainReaderPromptNamesTheOutputFile pins that the chain lane orders the
// same file write as the plain reader lane, before its own marker-before-message
// ordering: the wording of the path sentence must not drift between the two
// templates, only the block and the marker order may differ.
func TestChainReaderPromptNamesTheOutputFile(t *testing.T) {
	t.Parallel()

	st := storetest.New(t)
	rt := Runtime{Store: st}
	b := store.Binding{Name: "shop-rev", CWD: "/repo", Round: 2, Shape: store.ShapeReader, Role: "reviewer"}

	got := chainReaderPromptFor(rt, b, "/s/002-prompt.md", "/s/002-done", "verdict: pass")

	output := st.OutputPath("shop-rev", 2, "reviewer", "findings")
	writeOrder := "Write your findings to " + output + ", in full and finished"
	if !strings.Contains(got, writeOrder) {
		t.Errorf("chain reader prompt must order the runner to write %s:\n%s", output, got)
	}
	if strings.Contains(got, "Your final message is your findings") {
		t.Errorf("chain reader prompt still makes the final message the whole deliverable:\n%s", got)
	}
	// The write is ordered before the marker, and the marker before the block
	// message: that ordering is the chain lane's whole close contract.
	writeAt := strings.Index(got, writeOrder)
	markerAt := strings.Index(got, "create this empty file")
	blockAt := strings.Index(got, "It must end with this block")
	if writeAt >= markerAt || markerAt >= blockAt {
		t.Errorf("chain reader prompt order is write(%d) then marker(%d) then block(%d):\n%s",
			writeAt, markerAt, blockAt, got)
	}
}

func TestSendHeadlessTierYoloOverrideAndRoundClose(t *testing.T) {
	t.Parallel()

	fr := newFakeRunner()
	// Create an agy candidate without extra_args so TierYolo adds --dangerously-skip-permissions cleanly
	rt := newRuntime(t)
	rt.Candidates = candidateSet(t, `[{"harness":"agy","provider":"test","model":"m","roles":["builder"]}]`)
	rt.Runner = fr
	_, err := Bind(context.Background(), rt, BindOptions{
		Name:         "webshop",
		Candidate:    "agy/test/m",
		MasterMindID: testMasterMindName,
		CWD:          "/repo",
		Headless:     true,
	})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}

	src := writePlan(t, "# do yolo")
	res, err := Send(context.Background(), rt, "webshop", src, SendOptions{Tier: "yolo", AllowYolo: true})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if res.Round != 1 {
		t.Errorf("round = %d, want 1", res.Round)
	}

	stored, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if stored.RoundTier != "yolo" {
		t.Errorf("RoundTier = %q, want %q", stored.RoundTier, "yolo")
	}

	if len(fr.specs) != 1 {
		t.Fatalf("got %d specs, want 1", len(fr.specs))
	}
	hasYoloFlag := false
	for _, arg := range fr.specs[0].Argv {
		if arg == "--dangerously-skip-permissions" {
			hasYoloFlag = true
			break
		}
	}
	if !hasYoloFlag {
		t.Errorf("expected --dangerously-skip-permissions in argv, got %v", fr.specs[0].Argv)
	}

	entries, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	var planEntry *store.LogEntry
	for i := range entries {
		if entries[i].Round == 1 && entries[i].Kind == store.KindPrompt {
			planEntry = &entries[i]
			break
		}
	}
	if planEntry == nil {
		t.Fatal("no plan entry found in log")
	}
	if planEntry.Tier != "yolo" {
		t.Errorf("plan entry Tier = %q, want %q", planEntry.Tier, "yolo")
	}

	// Now round close via queueReport
	err = rt.Store.WithLock(func(tx *store.Tx) error {
		cur, err := tx.Load("webshop")
		if err != nil {
			return err
		}
		entries, err := tx.ReadLog("webshop")
		if err != nil {
			return err
		}
		next, err := queueReport(context.Background(), rt, tx, cur, entries, "/dev/null", "done", "test", nil, nil, nil, nil, "", false, "", pathscope.Verdict{})
		if err != nil {
			return err
		}
		return tx.Save(next)
	})
	if err != nil {
		t.Fatalf("queueReport round close: %v", err)
	}

	closedB, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load after close: %v", err)
	}
	if closedB.RoundTier != "" {
		t.Errorf("RoundTier after round close = %q, want empty", closedB.RoundTier)
	}
}

// TestSendKillsTheBuilderWhenTheSendFailsAfterSpawn pins that a failure after
// the process started must stop it and say so, so a busy db never leaves an
// untracked builder running.
func TestSendKillsTheBuilderWhenTheSendFailsAfterSpawn(t *testing.T) {
	fr := newFakeRunner()
	rt, _ := seedHeadless(t, fr)

	before, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	old := sendAfterSpawn
	sendAfterSpawn = func(name string) error { return errors.New("injected") }
	t.Cleanup(func() { sendAfterSpawn = old })

	_, err = Send(context.Background(), rt, "webshop", writePlan(t, "do it"), SendOptions{})
	if err == nil {
		t.Fatal("Send returned nil, want an error")
	}
	if !strings.Contains(err.Error(), "injected") || !strings.Contains(err.Error(), "was stopped") {
		t.Errorf("Send error = %q, want it to contain both %q and %q", err, "injected", "was stopped")
	}

	if len(fr.handles) != 1 {
		t.Fatalf("Start was called %d times, want 1", len(fr.handles))
	}
	if len(fr.kills) != 1 || fr.kills[0] != fr.handles[0] {
		t.Errorf("kills = %+v, want exactly the handle Start returned (%+v)", fr.kills, fr.handles[0])
	}

	after, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load after: %v", err)
	}
	if after.Builder.PID != before.Builder.PID {
		t.Errorf("builder PID = %d, want unchanged %d", after.Builder.PID, before.Builder.PID)
	}
	if after.Round != before.Round {
		t.Errorf("round = %d, want unchanged %d", after.Round, before.Round)
	}
	entries, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	for _, e := range entries {
		if e.Kind == store.KindPrompt && e.Round == 1 {
			t.Errorf("log has a plan entry for round 1, want none: %+v", e)
		}
	}
}

// TestSendRefusesWhileTheRoundsScopeIsActive pins that when the round's
// scope unit is still loaded, Send refuses before it spawns anything, with
// ErrScopeActive, and leaves no plan file or NEEDS YOU behind.
func TestSendRefusesWhileTheRoundsScopeIsActive(t *testing.T) {
	t.Parallel()

	fr := newFakeRunner()
	rt, _ := seedHeadless(t, fr)
	rt.Scope = &spawn.ScopeSpec{}

	b, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	fr.scopeActive = map[string]bool{scopeUnitName(b): true}

	_, err = Send(context.Background(), rt, "webshop", writePlan(t, "do it"), SendOptions{})
	if !errors.Is(err, ErrScopeActive) {
		t.Fatalf("Send = %v, want errors.Is(..., ErrScopeActive)", err)
	}
	if len(fr.specs) != 0 {
		t.Errorf("Start was called %d times, want 0", len(fr.specs))
	}
	after, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load after: %v", err)
	}
	if after.State == store.StateNeedsYou {
		t.Errorf("State = %q, want not NEEDS YOU", after.State)
	}
	if _, err := os.Stat(rt.Store.PromptPath("webshop", b.Round)); !os.IsNotExist(err) {
		t.Errorf("plan file for round %d exists, want none (err=%v)", b.Round, err)
	}
}

// TestSendWithScopesOffNeverProbesAScope pins the guard's precondition: with
// rt.Scope nil, no scope unit can exist, so Send never asks the runner about
// one and the send proceeds normally.
func TestSendWithScopesOffNeverProbesAScope(t *testing.T) {
	t.Parallel()

	fr := newFakeRunner()
	rt, _ := seedHeadless(t, fr)

	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "do it"), SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(fr.scopeQueries) != 0 {
		t.Errorf("scopeQueries = %v, want none (rt.Scope is nil)", fr.scopeQueries)
	}
}

// closeWebshopRoundOne reconciles webshop's round 1 on its marker and report
// and persists the result, so a later Send sees round 2. Reconcile itself does
// not save -- the daemon's tick does -- so a test must.
func closeWebshopRoundOne(t *testing.T, rt Runtime, b store.Binding) store.Binding {
	t.Helper()
	if err := os.WriteFile(rt.Store.ReportPath("webshop", 1), []byte("done"), 0o644); err != nil {
		t.Fatal(err)
	}
	touch(t, rt.Store.DonePath("webshop", 1))
	// The close is the setup, not the wait: the runner is already gone, so
	// the tick closes on the marker instead of holding for the exit.
	if fr, ok := rt.Runner.(*fakeRunner); ok && b.Builder.PID != 0 {
		fr.script(b.Builder.PID, false)
	}
	got, err := reconcile(t, rt, b)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got.Round != 2 {
		t.Fatalf("Round = %d, want 2 after the close", got.Round)
	}
	if err := rt.Store.Save(got); err != nil {
		t.Fatal(err)
	}
	return got
}

// roundTwoWithActivePreviousScope closes round 1 on its marker and report, so
// the binding is at round 2, then turns scopes on and scripts round 1's unit
// active: the state the send-time guard exists for. It returns the runtime, the
// round-2 binding and round 1's unit base name.
func roundTwoWithActivePreviousScope(t *testing.T, fr *fakeRunner) (Runtime, store.Binding, string) {
	t.Helper()
	rt, b := sentHeadless(t, fr)
	got := closeWebshopRoundOne(t, rt, b)
	rt.Scope = &spawn.ScopeSpec{}
	unit := scopeUnitNameFor(scopeRound, got.Owner, got.Name, 1, "")
	fr.scopeActive = map[string]bool{unit: true}
	return rt, got, unit
}

// TestSendReapsAnEarlierRoundsScopeBeforeItStarts pins the send-time guard's
// first half: the round before the one being sent still holds a scope, so Send
// ends it before staging round 2 and then starts the new process.
func TestSendReapsAnEarlierRoundsScopeBeforeItStarts(t *testing.T) {
	t.Parallel()

	fr := newFakeRunner()
	rt, b, unit := roundTwoWithActivePreviousScope(t, fr)
	if len(fr.specs) != 1 {
		t.Fatalf("setup started %d processes, want 1", len(fr.specs))
	}

	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "round two"), SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(fr.scopeStops) != 1 || fr.scopeStops[0] != unit {
		t.Errorf("scopeStops = %v, want [%s]", fr.scopeStops, unit)
	}
	if len(fr.specs) != 2 {
		t.Errorf("specs = %d, want 2: one new process for round 2", len(fr.specs))
	}
	if _, err := os.Stat(rt.Store.PromptPath("webshop", b.Round)); err != nil {
		t.Errorf("plan for round %d: %v, want it to exist", b.Round, err)
	}
}

// TestSendRefusesWhenAnEarlierRoundsScopeCannotBeEnded pins the refusal: when
// the previous round's scope will not end, Send refuses with ErrScopeActive
// before it stages anything, so no plan file and no NEEDS YOU are left behind.
func TestSendRefusesWhenAnEarlierRoundsScopeCannotBeEnded(t *testing.T) {
	t.Parallel()

	fr := newFakeRunner()
	rt, b, _ := roundTwoWithActivePreviousScope(t, fr)
	fr.scopeStopErr = errors.New("systemctl: stop failed")

	_, err := Send(context.Background(), rt, "webshop", writePlan(t, "round two"), SendOptions{})
	if !errors.Is(err, ErrScopeActive) {
		t.Fatalf("Send = %v, want errors.Is(..., ErrScopeActive)", err)
	}
	if len(fr.specs) != 1 {
		t.Errorf("Start was called %d times, want 1 (the setup's)", len(fr.specs))
	}
	if _, err := os.Stat(rt.Store.PromptPath("webshop", b.Round)); !os.IsNotExist(err) {
		t.Errorf("plan file for round %d exists, want none (err=%v)", b.Round, err)
	}
}

// proberOnlyRunner is a Runner that can see a scope but not end one: it embeds
// spawn.Runner for the method set and adds only ScopeActive, so a type
// assertion to spawn.ScopeStopper must fail.
type proberOnlyRunner struct {
	spawn.Runner
	active map[string]bool
}

func (r proberOnlyRunner) ScopeActive(_ context.Context, unit string) (bool, error) {
	dbtest.TxLint()
	return r.active[unit], nil
}

// TestSendRefusesAScopeItsRunnerCannotEnd pins the missing-stopper case: a
// runner that can see the previous round's loaded scope but cannot end it
// refuses the send rather than start a second builder beside it.
func TestSendRefusesAScopeItsRunnerCannotEnd(t *testing.T) {
	t.Parallel()

	fr := newFakeRunner()
	rt, b, unit := roundTwoWithActivePreviousScope(t, fr)
	rt.Runner = proberOnlyRunner{active: map[string]bool{unit: true}}

	_, err := Send(context.Background(), rt, "webshop", writePlan(t, "round two"), SendOptions{})
	if !errors.Is(err, ErrScopeActive) {
		t.Fatalf("Send = %v, want errors.Is(..., ErrScopeActive)", err)
	}
	if len(fr.specs) != 1 {
		t.Errorf("Start was called %d times, want 1 (the setup's)", len(fr.specs))
	}
	if _, err := os.Stat(rt.Store.PromptPath("webshop", b.Round)); !os.IsNotExist(err) {
		t.Errorf("plan file for round %d exists, want none (err=%v)", b.Round, err)
	}
}

// TestSendWithScopesOffNeverProbesAnEarlierRoundsScope pins the earlier-round
// guard's precondition: with rt.Scope nil, a round-2 send never asks about
// round 1's scope and proceeds normally.
func TestSendWithScopesOffNeverProbesAnEarlierRoundsScope(t *testing.T) {
	t.Parallel()

	fr := newFakeRunner()
	rt, b := sentHeadless(t, fr)
	closeWebshopRoundOne(t, rt, b)

	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "round two"), SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(fr.scopeQueries) != 0 {
		t.Errorf("scopeQueries = %v, want none (rt.Scope is nil)", fr.scopeQueries)
	}
	if len(fr.scopeStops) != 0 {
		t.Errorf("scopeStops = %v, want none (rt.Scope is nil)", fr.scopeStops)
	}
}

func TestSendHeadlessNoTierDefaultsToHarness(t *testing.T) {
	t.Parallel()

	fr := newFakeRunner()
	rt, _ := seedHeadless(t, fr)

	src := writePlan(t, "# do default")
	res, err := Send(context.Background(), rt, "webshop", src, SendOptions{})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if res.Round != 1 {
		t.Errorf("round = %d, want 1", res.Round)
	}

	entries, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	var planEntry *store.LogEntry
	for i := range entries {
		if entries[i].Round == 1 && entries[i].Kind == store.KindPrompt {
			planEntry = &entries[i]
			break
		}
	}
	if planEntry == nil {
		t.Fatal("no plan entry found in log")
	}
	if planEntry.Tier != "harness" {
		t.Errorf("plan entry Tier = %q, want %q", planEntry.Tier, "harness")
	}

	// Verify argv carries the candidate's extra_args.
	if len(fr.specs) != 1 {
		t.Fatalf("got %d specs, want 1", len(fr.specs))
	}
	planPath := rt.Store.PromptPath("webshop", 1)
	reportPath := rt.Store.ReportPath("webshop", 1)
	donePath := rt.Store.DonePath("webshop", 1)
	b, _ := rt.Store.Load("webshop")
	wantPrompt := composePrompt(rt, nil, b, planPath, reportPath, donePath)
	wantArgv := []string{
		"agy", "-p", wantPrompt, "--model", "m", "--agent", "plan-executor",
		"--output-format", "stream-json", "--print-timeout", "24h0m0s", "--add-dir", "/repo",
		"--add-dir", rt.Store.OutDir("webshop"), "--dangerously-skip-permissions",
	}
	if !reflect.DeepEqual(fr.specs[0].Argv, wantArgv) {
		t.Errorf("argv =\n%v\nwant =\n%v", fr.specs[0].Argv, wantArgv)
	}
	if !b.FinishPending {
		t.Error("FinishPending = false, want true after Send opens a round")
	}
}

// TestSendDryRunPaneMakesNoWrites pins the dry run's contract for a pane
// binding: it describes the round Send would open and writes nothing -- no
// staged plan, no log entry, no prompt, no change to the binding.
// endProcess scripts the binding's recorded process as exited, so a second
// Send into the same binding is allowed: one process per round.
func endProcess(t *testing.T, rt Runtime, b store.Binding) {
	t.Helper()
	fr, ok := rt.Runner.(*fakeRunner)
	if !ok {
		t.Fatalf("runtime has no fakeRunner")
	}
	if b.Builder.PID != 0 {
		fr.script(b.Builder.PID, false)
	}
}

// TestSendDryRunHeadlessShowsArgv pins that a dry run of a headless binding
// reports the launch it would use -- the harness binary first -- without
// starting anything.
func TestSendDryRunHeadlessShowsArgv(t *testing.T) {
	t.Parallel()

	fr := newFakeRunner()
	rt, _ := seedHeadless(t, fr)

	d, err := SendDryRun(context.Background(), rt, "webshop", writePlan(t, "# do the thing"), SendOptions{})
	if err != nil {
		t.Fatalf("SendDryRun: %v", err)
	}
	if d.Mode != "headless" {
		t.Errorf("Mode = %q, want headless", d.Mode)
	}
	h, ok := harness.Lookup("agy")
	if !ok || h.Binary == "" {
		t.Fatal("no agy harness to name")
	}
	if !strings.HasPrefix(d.Where, h.Binary) {
		t.Errorf("Where = %q, want it to start with the harness binary %q", d.Where, h.Binary)
	}
	if len(fr.specs) != 0 {
		t.Errorf("a dry run must start nothing: %+v", fr.specs)
	}
}

// TestSendDryRunGateNote pins the advisory gate note: a rate-limited candidate
// still dry-runs, but the note says the daemon would switch after the start.
func TestSendDryRunGateNote(t *testing.T) {
	t.Parallel()

	rt, _ := seedBound(t)

	if _, err := availability.Unavailable(AvailabilityDeps(rt), testAgyRef, time.Time{}, "quota"); err != nil {
		t.Fatalf("Unavailable: %v", err)
	}

	d, err := SendDryRun(context.Background(), rt, "webshop", writePlan(t, "# x"), SendOptions{})
	if err != nil {
		t.Fatalf("SendDryRun: %v", err)
	}
	if !strings.Contains(d.GateNote, "rate-limited") {
		t.Errorf("GateNote = %q, want it to say rate-limited", d.GateNote)
	}
	if !strings.Contains(d.GateNote, "would switch") {
		t.Errorf("GateNote = %q, want it to say the daemon would switch", d.GateNote)
	}
}

func TestSendPreflightClaudeArgvPromptReadGrant(t *testing.T) {
	t.Parallel()

	rt := newRuntime(t)
	rt.Runner = newFakeRunner()

	b, err := Bind(context.Background(), rt, BindOptions{
		Name: "claude-bound", Candidate: testClaudeRef, Tier: "read", MasterMindID: testMasterMindName, CWD: "/repo",
	})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}

	planFile := writePlan(t, "# test plan")
	pfRead, err := sendPreflight(context.Background(), rt, "claude-bound", planFile, SendOptions{})
	if err != nil {
		t.Fatalf("sendPreflight read: %v", err)
	}

	wantRule := "--allowedTools=Read(/" + rt.Store.PromptPath("claude-bound", b.Round) + ")"
	found := false
	for _, a := range pfRead.argv {
		if a == wantRule {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("claude read argv want %q, got %v", wantRule, pfRead.argv)
	}

	pfYolo, err := sendPreflight(context.Background(), rt, "claude-bound", planFile, SendOptions{Tier: "yolo", AllowYolo: true})
	if err != nil {
		t.Fatalf("sendPreflight yolo: %v", err)
	}
	for _, a := range pfYolo.argv {
		if strings.HasPrefix(a, "--allowedTools=") {
			t.Errorf("claude yolo argv must not contain --allowedTools: %v", pfYolo.argv)
		}
	}
}

func TestSendDryRunTierFrom(t *testing.T) {
	t.Parallel()

	rt := newRuntime(t)
	rt.Runner = newFakeRunner()

	_, err := Bind(context.Background(), rt, BindOptions{
		Name: "claude-bound", Candidate: testClaudeRef, Tier: "read", MasterMindID: testMasterMindName, CWD: "/repo",
	})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	planFile := writePlan(t, "# dry run test")

	dBinding, err := SendDryRun(context.Background(), rt, "claude-bound", planFile, SendOptions{})
	if err != nil {
		t.Fatalf("SendDryRun: %v", err)
	}
	wantBindingFrom := "binding (fixed at bind; rebind to pick up config changes)"
	if dBinding.TierFrom != wantBindingFrom {
		t.Errorf("d.TierFrom = %q, want %q", dBinding.TierFrom, wantBindingFrom)
	}
	renderedBinding := RenderDryRun(dBinding)
	if !strings.Contains(renderedBinding, "("+wantBindingFrom+")") {
		t.Errorf("RenderDryRun must contain %q: %s", wantBindingFrom, renderedBinding)
	}

	dOverride, err := SendDryRun(context.Background(), rt, "claude-bound", planFile, SendOptions{Tier: "harness"})
	if err != nil {
		t.Fatalf("SendDryRun with --tier: %v", err)
	}
	wantOverrideFrom := "round override (--tier)"
	if dOverride.TierFrom != wantOverrideFrom {
		t.Errorf("d.TierFrom = %q, want %q", dOverride.TierFrom, wantOverrideFrom)
	}
	renderedOverride := RenderDryRun(dOverride)
	if !strings.Contains(renderedOverride, "("+wantOverrideFrom+")") {
		t.Errorf("RenderDryRun must contain %q: %s", wantOverrideFrom, renderedOverride)
	}

	data, err := json.Marshal(dOverride)
	if err != nil {
		t.Fatalf("json.Marshal(DryRun): %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	val, ok := raw["tier_from"]
	if !ok {
		t.Errorf("json representation must include \"tier_from\" key: %s", string(data))
	} else if val != wantOverrideFrom {
		t.Errorf("raw[\"tier_from\"] = %v, want %q", val, wantOverrideFrom)
	}
}

// TestSendDryRunErrorsMatchSend pins that for every precondition, the dry run
// returns the identical error Send would, exit-1 text included, and writes
// nothing on the way.
func TestSendDryRunErrorsMatchSend(t *testing.T) {
	t.Parallel()

	type dryRunCase struct {
		name  string
		opts  SendOptions
		setup func(t *testing.T) (Runtime, *fakeRunner, string, string)
	}

	broken := func(t *testing.T) (Runtime, *fakeRunner, string, string) {
		rt, _ := seedBound(t)
		b, err := rt.Store.Load("webshop")
		if err != nil {
			t.Fatal(err)
		}
		b.State = store.StateBroken
		if err := rt.Store.Save(b); err != nil {
			t.Fatal(err)
		}
		return rt, nil, "webshop", writePlan(t, "# x")
	}
	capped := func(t *testing.T) (Runtime, *fakeRunner, string, string) {
		rt, _ := seedBound(t)
		b, err := rt.Store.Load("webshop")
		if err != nil {
			t.Fatal(err)
		}
		b.Round, b.RoundCap = 5, 3
		if err := rt.Store.Save(b); err != nil {
			t.Fatal(err)
		}
		return rt, nil, "webshop", writePlan(t, "# x")
	}
	headlessBusy := func(t *testing.T) (Runtime, *fakeRunner, string, string) {
		fr := newFakeRunner()
		rt, _ := seedHeadless(t, fr)
		// Prime a live process: unscripted, the fake reports it alive forever.
		if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "# one"), SendOptions{}); err != nil {
			t.Fatalf("prime Send: %v", err)
		}
		return rt, fr, "webshop", writePlan(t, "# two")
	}
	headlessNoRunner := func(t *testing.T) (Runtime, *fakeRunner, string, string) {
		rt, _ := seedHeadless(t, newFakeRunner())
		rt.Runner = nil
		return rt, nil, "webshop", writePlan(t, "# x")
	}

	// The missing-plan case's path is fixed once: the error text names the
	// file, and t.TempDir() mints a new directory on every call.
	missingPlan := filepath.Join(t.TempDir(), "nope.md")
	cases := []dryRunCase{
		{"missing plan file", SendOptions{}, func(t *testing.T) (Runtime, *fakeRunner, string, string) {
			rt, _ := seedBound(t)
			return rt, nil, "webshop", missingPlan
		}},
		{"unknown binding", SendOptions{}, func(t *testing.T) (Runtime, *fakeRunner, string, string) {
			rt, _ := seedBound(t)
			return rt, nil, "ghost", writePlan(t, "# x")
		}},
		{"broken binding", SendOptions{}, broken},
		{"round cap", SendOptions{}, capped},
		{"headless busy", SendOptions{}, headlessBusy},
		{"headless without runner", SendOptions{}, headlessNoRunner},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rtDry, frDry, nameDry, fileDry := c.setup(t)
			rtSend, _, nameSend, fileSend := c.setup(t)

			nBefore, err := rtDry.Store.ReadLog(nameDry)
			if err != nil {
				t.Fatalf("ReadLog: %v", err)
			}
			planPath := rtDry.Store.PromptPath(nameDry, 1)
			_, statBefore := os.Stat(planPath)
			planExisted := statBefore == nil
			specsBefore := 0
			if frDry != nil {
				specsBefore = len(frDry.specs)
			}

			_, dryErr := SendDryRun(context.Background(), rtDry, nameDry, fileDry, c.opts)
			if dryErr == nil {
				t.Fatal("SendDryRun: want the error Send gives, got nil")
			}
			_, sendErr := Send(context.Background(), rtSend, nameSend, fileSend, c.opts)
			if sendErr == nil {
				t.Fatal("Send: want an error, got nil")
			}
			if dryErr.Error() != sendErr.Error() {
				t.Errorf("dry run error %q != send error %q", dryErr, sendErr)
			}

			// The dry run wrote nothing.
			if frDry != nil && len(frDry.specs) != specsBefore {
				t.Errorf("dry run started a process: %+v", frDry.specs[specsBefore:])
			}
			nAfter, err := rtDry.Store.ReadLog(nameDry)
			if err != nil {
				t.Fatalf("ReadLog: %v", err)
			}
			if len(nAfter) != len(nBefore) {
				t.Errorf("dry run changed the log: %d -> %d", len(nBefore), len(nAfter))
			}
			_, statAfter := os.Stat(planPath)
			if (statAfter == nil) != planExisted {
				t.Error("dry run changed whether the plan file exists")
			}
		})
	}
}

// TestRenderDryRunShape pins the exact rendered shape of a dry run: the seven
// labelled lines, in order, with the 1024-based size.
func TestRenderDryRunShape(t *testing.T) {
	t.Parallel()

	d := DryRun{
		Name:          "api-auth",
		Round:         5,
		Mode:          "headless",
		Candidate:     "agy/google/gemini-3.8-flash-high",
		CandidateName: "gemini-3.8-flash-high",
		Where:         "/usr/bin/agy -p",
		PromptPath:    "/home/p/.local/state/relevo/api-auth/005-prompt.md",
		PromptFrom:    "./plan.md",
		PromptBytes:   4198,
		ReportPath:    "/home/p/.local/state/relevo/api-auth/005-report.md",
		DonePath:      "/home/p/.local/state/relevo/api-auth/005-done",
		Tier:          "yolo",
		TierFrom:      "round override (--tier)",
		PromptHead: []string{
			`relevo: round 5 · to runner "api-auth" · from the MasterMind (not the human)`,
			"Your working tree is: /home/p/.worktrees/api-auth",
		},
	}
	want := `would send round 5 to api-auth
  runner    headless gemini-3.8-flash-high
  where     /usr/bin/agy -p
  tier      yolo  (round override (--tier))
  prompt    /home/p/.local/state/relevo/api-auth/005-prompt.md  (staged from ./plan.md, 4.1 KiB)
  report    /home/p/.local/state/relevo/api-auth/005-report.md
  marker    /home/p/.local/state/relevo/api-auth/005-done
  head      relevo: round 5 · to runner "api-auth" · from the MasterMind (not the human)
            Your working tree is: /home/p/.worktrees/api-auth
`
	got := RenderDryRun(d)
	if got != want {
		t.Errorf("RenderDryRun:\n%s\nwant:\n%s", got, want)
	}

	// The seven labelled lines appear in this order.
	at := -1
	for _, label := range []string{"runner", "where", "tier", "prompt", "report", "marker", "head"} {
		i := strings.Index(got, "  "+label+" ")
		if i < 0 {
			t.Fatalf("no %q line in:\n%s", label, got)
		}
		if i < at {
			t.Errorf("label %q is out of order", label)
		}
		at = i
	}

	// A gated candidate's note rides on the builder line.
	d.GateNote = "rate-limited until 00:26; the daemon would switch after start"
	if !strings.Contains(RenderDryRun(d), "(rate-limited until 00:26; the daemon would switch after start)") {
		t.Errorf("the gate note must render on the builder line:\n%s", RenderDryRun(d))
	}
}

// TestVerifyPolicyDefault pins that an explicit SendOptions.Verify
// wins, and a plain Send takes policy.json verify.default.
func TestVerifyPolicyDefault(t *testing.T) {
	t.Parallel()

	rt, _ := seedBound(t)
	rt.Policy.Verify = &policy.VerifyPolicy{Default: true}

	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "do it"), SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	b, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !b.RoundVerify {
		t.Errorf("RoundVerify = false, want true from policy verify.default")
	}
	endProcess(t, rt, b)

	// An explicit --no-verify beats the policy default.
	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "again"), SendOptions{Verify: ptr(false)}); err != nil {
		t.Fatalf("second Send: %v", err)
	}
	b, err = rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if b.RoundVerify {
		t.Errorf("RoundVerify = true after Send{Verify: false}, want false")
	}
}

// switchSetup binds webshop on agy/test/m with a fake runner -- the setup
// TestSendHeadlessTierYoloOverrideAndRoundClose uses -- for the --candidate
// tests. Every local builder is headless, so the runner drives the round.
func switchSetup(t *testing.T) (Runtime, *fakeRunner) {
	t.Helper()
	fr := newFakeRunner()
	rt := newRuntime(t)
	rt.Runner = fr
	if _, err := Bind(context.Background(), rt, BindOptions{
		Name:         "webshop",
		Candidate:    testAgyRef,
		MasterMindID: testMasterMindName,
		CWD:          "/repo",
		Headless:     true,
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	return rt, fr
}

// TestSendBuilderMovesTheCandidateAndPersists pins that --candidate starts
// the round on the named candidate, files its pick entry before the plan
// entry, and the change persists into the next plain send.
//
// Mutation check (required): drop the in-lock applyBuilder, leaving only the
// preflight substitution, and this test fails on the persisted
// BuilderCandidate assertion.
func TestSendBuilderMovesTheCandidateAndPersists(t *testing.T) {
	t.Parallel()

	rt, fr := switchSetup(t)

	res, err := Send(context.Background(), rt, "webshop", writePlan(t, "# go"), SendOptions{Builder: testClaudeRef})
	if err != nil {
		t.Fatalf("Send --builder: %v", err)
	}
	if !strings.Contains(res.Pick, "claude-m") || !strings.Contains(res.Pick, "policy bypassed") {
		t.Errorf("res.Pick = %q, want a pick line naming claude-m with policy bypassed", res.Pick)
	}

	stored, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if stored.BuilderCandidate != testClaudeRef {
		t.Fatalf("BuilderCandidate = %q, want %q", stored.BuilderCandidate, testClaudeRef)
	}
	if stored.Builder.Kind != "claude" {
		t.Errorf("Builder.Kind = %q, want claude", stored.Builder.Kind)
	}

	if len(fr.specs) != 1 {
		t.Fatalf("specs = %d, want 1", len(fr.specs))
	}
	if fr.specs[0].Argv[0] != "claude" {
		t.Errorf("argv[0] = %q, want the new candidate's binary claude", fr.specs[0].Argv[0])
	}

	entries, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	planIdx := -1
	for i, e := range entries {
		if e.Round == 1 && e.Kind == store.KindPrompt {
			planIdx = i
			break
		}
	}
	if planIdx < 1 {
		t.Fatalf("plan entry not found after a bind pick: %+v", entries)
	}
	if prev := entries[planIdx-1]; prev.Kind != store.KindPick || prev.Direction != store.DirToMasterMind || !strings.Contains(prev.Note, testClaudeRef) {
		t.Errorf("entry before the plan = %+v, want a pick naming %s", prev, testClaudeRef)
	}

	endProcess(t, rt, stored)
	res2, err := Send(context.Background(), rt, "webshop", writePlan(t, "# again"), SendOptions{})
	if err != nil {
		t.Fatalf("plain Send: %v", err)
	}
	if res2.Pick != "" {
		t.Errorf("res2.Pick = %q, want empty for a plain send", res2.Pick)
	}
	if len(fr.specs) != 2 {
		t.Fatalf("specs = %d, want 2", len(fr.specs))
	}
	if fr.specs[1].Argv[0] != "claude" {
		t.Errorf("second argv[0] = %q, want claude (the change must persist)", fr.specs[1].Argv[0])
	}
}

// TestSendRecordsPickAndPlanInOrderInOneWrite pins that a --candidate send
// writes the pick entry and the plan entry in one write, so they land with
// consecutive seqs in that order, and the binding carries the spawned pid.
func TestSendRecordsPickAndPlanInOrderInOneWrite(t *testing.T) {
	t.Parallel()

	rt, fr := switchSetup(t)

	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "# go"), SendOptions{Builder: testClaudeRef}); err != nil {
		t.Fatalf("Send --builder: %v", err)
	}

	b, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(fr.handles) != 1 {
		t.Fatalf("handles = %d, want 1", len(fr.handles))
	}
	if b.Builder.PID != fr.handles[0].PID {
		t.Errorf("Builder.PID = %d, want the spawned %d", b.Builder.PID, fr.handles[0].PID)
	}

	entries, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	planIdx := -1
	for i, e := range entries {
		if e.Round == b.Round && e.Kind == store.KindPrompt {
			planIdx = i
			break
		}
	}
	if planIdx < 1 {
		t.Fatalf("no plan entry for round %d after a pick: %+v", b.Round, entries)
	}
	pick := entries[planIdx-1]
	if pick.Kind != store.KindPick {
		t.Fatalf("entry before the plan = %+v, want the round's pick", pick)
	}
	if pick.Round != b.Round {
		t.Errorf("pick.Round = %d, want %d", pick.Round, b.Round)
	}
	if pick.Seq == 0 || entries[planIdx].Seq != pick.Seq+1 {
		t.Errorf("seqs = pick %d, plan %d; want consecutive", pick.Seq, entries[planIdx].Seq)
	}

	endProcess(t, rt, b)
}

// TestSendBuilderRefusedWhileRoundOpen pins that an open round is
// refused before anything is staged or spawned.
func TestSendBuilderRefusedWhileRoundOpen(t *testing.T) {
	t.Parallel()

	rt, fr := switchSetup(t)
	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "# one"), SendOptions{}); err != nil {
		t.Fatalf("prime Send: %v", err)
	}

	before, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	planPath := rt.Store.PromptPath("webshop", 1)
	beforePlan, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatalf("read staged plan: %v", err)
	}

	_, err = Send(context.Background(), rt, "webshop", writePlan(t, "# two"), SendOptions{Builder: testClaudeRef})
	if err == nil {
		t.Fatal("Send --builder on an open round must be refused")
	}
	if !strings.Contains(err.Error(), "has round 1 open") || !strings.Contains(err.Error(), "relevo stop webshop ends it") {
		t.Errorf("err = %q, want the round-open refusal", err.Error())
	}
	var open *CandidateRoundOpenError
	if !errors.As(err, &open) || open.Name != "webshop" || open.Round != 1 {
		t.Errorf("err = %#v, want a *CandidateRoundOpenError for webshop round 1", err)
	}

	after, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if len(after) != len(before) {
		t.Errorf("log grew from %d to %d entries; a refusal writes nothing", len(before), len(after))
	}
	afterPlan, err := os.ReadFile(planPath)
	if err != nil || string(afterPlan) != string(beforePlan) {
		t.Errorf("plan was restaged: got (%q, %v), want %q", string(afterPlan), err, string(beforePlan))
	}
	if len(fr.specs) != 1 {
		t.Errorf("a refused send started a process: %d specs", len(fr.specs))
	}
}

// TestSendRefusedWhileDoneMarkerNotIngested pins that a round whose builder
// has already written its completion marker, but whose close the daemon has
// not yet ingested, is refused: the round is over, and restaging its plan
// would start a second builder the daemon would close on the stale marker.
func TestSendRefusedWhileDoneMarkerNotIngested(t *testing.T) {
	t.Parallel()

	rt, fr := switchSetup(t)
	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "# one"), SendOptions{}); err != nil {
		t.Fatalf("prime Send: %v", err)
	}
	b, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	endProcess(t, rt, b)

	touch(t, rt.Store.DonePath("webshop", 1))
	if err := os.WriteFile(rt.Store.ReportPath("webshop", 1), []byte("# report"), 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}

	before, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	planPath := rt.Store.PromptPath("webshop", 1)
	beforePlan, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatalf("read staged plan: %v", err)
	}

	_, err = Send(context.Background(), rt, "webshop", writePlan(t, "# two"), SendOptions{})
	if err == nil {
		t.Fatal("Send must be refused while the round's done marker is on disk")
	}
	if !errors.Is(err, ErrReportPending) {
		t.Errorf("err = %v, want it to wrap ErrReportPending", err)
	}
	if !strings.Contains(err.Error(), "001-done") {
		t.Errorf("err = %q, want it to name the 001-done marker", err.Error())
	}

	after, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if len(after) != len(before) {
		t.Errorf("log grew from %d to %d entries; a refusal writes nothing", len(before), len(after))
	}
	afterPlan, err := os.ReadFile(planPath)
	if err != nil || string(afterPlan) != string(beforePlan) {
		t.Errorf("plan was restaged: got (%q, %v), want %q", string(afterPlan), err, string(beforePlan))
	}
	if len(fr.specs) != 1 {
		t.Errorf("a refused send started a process: %d specs", len(fr.specs))
	}
}

// TestSendRefusedWhileReportNotIngested is the same refusal for a round whose
// builder wrote only its report: the report alone proves the builder is done,
// even though the marker has not appeared yet.
func TestSendRefusedWhileReportNotIngested(t *testing.T) {
	t.Parallel()

	rt, fr := switchSetup(t)
	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "# one"), SendOptions{}); err != nil {
		t.Fatalf("prime Send: %v", err)
	}
	b, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	endProcess(t, rt, b)

	if err := os.WriteFile(rt.Store.ReportPath("webshop", 1), []byte("# report"), 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}

	before, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	planPath := rt.Store.PromptPath("webshop", 1)
	beforePlan, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatalf("read staged plan: %v", err)
	}

	_, err = Send(context.Background(), rt, "webshop", writePlan(t, "# two"), SendOptions{})
	if err == nil {
		t.Fatal("Send must be refused while the round's report is on disk")
	}
	if !errors.Is(err, ErrReportPending) {
		t.Errorf("err = %v, want it to wrap ErrReportPending", err)
	}
	if !strings.Contains(err.Error(), "001-report.md") {
		t.Errorf("err = %q, want it to name 001-report.md", err.Error())
	}

	after, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if len(after) != len(before) {
		t.Errorf("log grew from %d to %d entries; a refusal writes nothing", len(before), len(after))
	}
	afterPlan, err := os.ReadFile(planPath)
	if err != nil || string(afterPlan) != string(beforePlan) {
		t.Errorf("plan was restaged: got (%q, %v), want %q", string(afterPlan), err, string(beforePlan))
	}
	if len(fr.specs) != 1 {
		t.Errorf("a refused send started a process: %d specs", len(fr.specs))
	}
}

// TestSendAfterExitWithoutReportStillResends pins the other side of the rule:
// a builder that died without writing either file leaves the round re-sendable.
func TestSendAfterExitWithoutReportStillResends(t *testing.T) {
	t.Parallel()

	rt, fr := switchSetup(t)
	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "# one"), SendOptions{}); err != nil {
		t.Fatalf("prime Send: %v", err)
	}
	b, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	endProcess(t, rt, b)

	res, err := Send(context.Background(), rt, "webshop", writePlan(t, "# two"), SendOptions{})
	if err != nil {
		t.Fatalf("Send after an exit without a report: %v", err)
	}
	if res.Round != 1 {
		t.Errorf("Round = %d, want 1 (Send never advances the round)", res.Round)
	}
	if len(fr.specs) != 2 {
		t.Errorf("specs = %d, want a second process started", len(fr.specs))
	}
}

// TestSendProceedsOnceRoundClosed pins that the refusal is tied to the current
// round, not to the files: once the round closes (the daemon ingests the marker
// and advances), the next round has no marker and the send goes through, staged
// at the new round's plan path.
func TestSendProceedsOnceRoundClosed(t *testing.T) {
	t.Parallel()

	rt, fr := switchSetup(t)
	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "# one"), SendOptions{}); err != nil {
		t.Fatalf("prime Send: %v", err)
	}
	b, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	endProcess(t, rt, b)
	touch(t, rt.Store.DonePath("webshop", 1))
	if err := os.WriteFile(rt.Store.ReportPath("webshop", 1), []byte("# report"), 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}

	got, closed := closeOnMarkerUnderLock(t, rt, b)
	if !closed || got.Round != 2 {
		t.Fatalf("closed=%v round=%d, want a close into round 2", closed, got.Round)
	}
	if err := rt.Store.Save(got); err != nil {
		t.Fatalf("save the closed binding: %v", err)
	}
	beforePlan, err := os.ReadFile(rt.Store.PromptPath("webshop", 1))
	if err != nil {
		t.Fatalf("read round-1 plan: %v", err)
	}

	res, err := Send(context.Background(), rt, "webshop", writePlan(t, "# two"), SendOptions{})
	if err != nil {
		t.Fatalf("Send after the round closed: %v", err)
	}
	if res.Round != 2 {
		t.Errorf("Round = %d, want 2", res.Round)
	}
	if _, err := os.Stat(rt.Store.PromptPath("webshop", 2)); err != nil {
		t.Errorf("plan not staged at 002-prompt.md: %v", err)
	}
	afterPlan, err := os.ReadFile(rt.Store.PromptPath("webshop", 1))
	if err != nil || string(afterPlan) != string(beforePlan) {
		t.Errorf("round-1 plan changed: got (%q, %v), want %q", string(afterPlan), err, string(beforePlan))
	}
	if len(fr.specs) != 2 {
		t.Errorf("specs = %d, want a second process started", len(fr.specs))
	}
}

// TestSendBuilderUnknownTokenWritesNothing pins that a token that does
// not resolve is refused with ErrBadBuilder before any write.
func TestSendBuilderUnknownTokenWritesNothing(t *testing.T) {
	t.Parallel()

	rt, fr := switchSetup(t)
	before, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}

	_, err = Send(context.Background(), rt, "webshop", writePlan(t, "# x"), SendOptions{Builder: "agy/test/nope"})
	if err == nil {
		t.Fatal("Send --builder with an unknown token must be refused")
	}
	if !errors.Is(err, ErrBadBuilder) {
		t.Errorf("err = %v, want it to wrap ErrBadBuilder", err)
	}
	if !strings.Contains(err.Error(), "unknown candidate") {
		t.Errorf("err = %q, want the unknown-candidate cause", err.Error())
	}

	after, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if len(after) != len(before) {
		t.Errorf("log grew from %d to %d entries; a refusal writes nothing", len(before), len(after))
	}
	if len(fr.specs) != 0 {
		t.Errorf("a refused send started a process: %d specs", len(fr.specs))
	}
}

// TestSendBuilderGatedTokenProceeds pins that an explicit pick of a
// rate-limited candidate proceeds, and the pick line records the bypass and
// names the live gate.
func TestSendBuilderGatedTokenProceeds(t *testing.T) {
	t.Parallel()

	rt, _ := switchSetup(t)
	if _, err := availability.Unavailable(AvailabilityDeps(rt), testClaudeRef, time.Time{}, "quota"); err != nil {
		t.Fatalf("Unavailable: %v", err)
	}

	res, err := Send(context.Background(), rt, "webshop", writePlan(t, "# go"), SendOptions{Builder: testClaudeRef})
	if err != nil {
		t.Fatalf("Send --builder with a gated token: %v", err)
	}
	if !strings.Contains(res.Pick, "policy bypassed") {
		t.Errorf("res.Pick = %q, want policy bypassed", res.Pick)
	}
	if !strings.Contains(res.Pick, "gated: rate-limited") {
		t.Errorf("res.Pick = %q, want the live gate named", res.Pick)
	}
	stored, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if stored.BuilderCandidate != testClaudeRef {
		t.Errorf("BuilderCandidate = %q, want %q", stored.BuilderCandidate, testClaudeRef)
	}
}

// TestSendDryRunBuilderMakesNoWrites pins that the dry run reports the
// new candidate and its argv, and writes nothing.
func TestSendDryRunBuilderMakesNoWrites(t *testing.T) {
	t.Parallel()

	rt, fr := switchSetup(t)
	before, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}

	d, err := SendDryRun(context.Background(), rt, "webshop", writePlan(t, "# dry"), SendOptions{Builder: testClaudeRef})
	if err != nil {
		t.Fatalf("SendDryRun --builder: %v", err)
	}
	if d.Candidate != testClaudeRef {
		t.Errorf("Candidate = %q, want %q", d.Candidate, testClaudeRef)
	}
	if !strings.HasPrefix(d.Where, "claude") {
		t.Errorf("Where = %q, want it to name the new candidate's binary", d.Where)
	}

	if len(fr.specs) != 0 {
		t.Errorf("a dry run started a process: %d specs", len(fr.specs))
	}
	after, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if len(after) != len(before) {
		t.Errorf("log grew from %d to %d entries; a dry run writes nothing", len(before), len(after))
	}
	if _, err := os.Stat(rt.Store.PromptPath("webshop", 1)); !os.IsNotExist(err) {
		t.Errorf("a dry run staged a plan: %v", err)
	}
}

// TestSendBuilderSameCandidateIsPlainSend pins that naming the binding's
// own candidate is a no-op -- no pick entry, no tier change, and the send
// proceeds exactly as a plain one.
func TestSendBuilderSameCandidateIsPlainSend(t *testing.T) {
	t.Parallel()

	rt, fr := switchSetup(t)

	res, err := Send(context.Background(), rt, "webshop", writePlan(t, "# go"), SendOptions{Builder: testAgyRef})
	if err != nil {
		t.Fatalf("Send --builder with the current token: %v", err)
	}
	if res.Pick != "" {
		t.Errorf("res.Pick = %q, want empty for a no-op", res.Pick)
	}
	if len(fr.specs) != 1 || fr.specs[0].Argv[0] != "agy" {
		t.Fatalf("specs = %+v, want exactly one agy round", fr.specs)
	}

	entries, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	var picks int
	var plan bool
	for _, e := range entries {
		if e.Round == 1 && e.Kind == store.KindPick {
			picks++
		}
		if e.Round == 1 && e.Kind == store.KindPrompt {
			plan = true
		}
	}
	if picks != 1 {
		t.Errorf("round 1 pick entries = %d, want only the bind's", picks)
	}
	if !plan {
		t.Error("no plan entry: the send did not proceed normally")
	}
}

// plannerSeedRows is the file registry the seed-cap cases run on: the builder
// and reviewer rows, beside a `planner` reader row that runs the architect
// definition.
func plannerSeedRows() map[string]roles.Row {
	return map[string]roles.Row{
		"builder":  {Candidates: []string{testClaudeRef}},
		"reviewer": {Candidates: []string{testClaudeRef}},
		"planner": {
			Shape:       ptr("reader"),
			Candidates:  []string{testClaudeRef},
			Definitions: map[string]roles.DefRow{"claude": {Agent: "architect"}},
		},
	}
}

// plannerSeedRuntime binds one actor (name, role) on a real repo, with a file
// registry that resolves `planner` to the architect definition.
func plannerSeedRuntime(t *testing.T, name, role string) Runtime {
	t.Helper()
	repo := readerRepo(t)
	rt := newRuntime(t)
	rt.Git = git.NewClient("git", 0, 0)
	rt.Runner = newFakeRunner()
	rt.Registry = rolesFileRegistry(t, rt.Candidates, rt.Policy, plannerSeedRows())
	if _, err := Bind(context.Background(), rt, BindOptions{
		Name: name, Role: role, Candidate: testClaudeRef,
		MasterMindID: testMasterMindName, CWD: repo,
	}); err != nil {
		t.Fatalf("Bind(%s, %q): %v", name, role, err)
	}
	return rt
}

// TestPlannerSeedCapRefusesOverCap pins that a seed over 4 KiB to a planner
// actor is refused in the preflight, naming the size and --force, and writes
// nothing.
func TestPlannerSeedCapRefusesOverCap(t *testing.T) {
	t.Parallel()

	rt := plannerSeedRuntime(t, "planner-bind", "planner")
	before, err := rt.Store.ReadLog("planner-bind")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}

	_, err = Send(context.Background(), rt, "planner-bind", writePlan(t, strings.Repeat("x", 4097)), SendOptions{})
	if err == nil {
		t.Fatal("Send(4097 bytes to a planner) = nil, want the cap refusal")
	}
	if !errors.Is(err, ErrSeedOverCap) {
		t.Errorf("refusal %v does not wrap ErrSeedOverCap", err)
	}
	for _, want := range []string{"4097", "--force"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %q", err, want)
		}
	}
	if _, statErr := os.Stat(rt.Store.PromptPath("planner-bind", 1)); !os.IsNotExist(statErr) {
		t.Errorf("refusal wrote a prompt file: %v", statErr)
	}
	after, err := rt.Store.ReadLog("planner-bind")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if len(after) != len(before) {
		t.Errorf("refusal wrote a log entry: %d -> %d", len(before), len(after))
	}
	b, err := rt.Store.Load("planner-bind")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if b.Round != 1 {
		t.Errorf("refusal advanced the round to %d, want 1", b.Round)
	}
}

// TestPlannerSeedCapForceSends: --force spends the cap and the round proceeds.
func TestPlannerSeedCapForceSends(t *testing.T) {
	t.Parallel()

	rt := plannerSeedRuntime(t, "planner-bind", "planner")
	if _, err := Send(context.Background(), rt, "planner-bind", writePlan(t, strings.Repeat("x", 4097)), SendOptions{Force: true}); err != nil {
		t.Fatalf("Send(4097 bytes, --force): %v", err)
	}
}

// TestPlannerSeedCapAtCapSends: 4096 bytes is not over the cap.
func TestPlannerSeedCapAtCapSends(t *testing.T) {
	t.Parallel()

	rt := plannerSeedRuntime(t, "planner-bind", "planner")
	if _, err := Send(context.Background(), rt, "planner-bind", writePlan(t, strings.Repeat("x", 4096)), SendOptions{}); err != nil {
		t.Fatalf("Send(4096 bytes): %v", err)
	}
}

// TestPlannerSeedCapSkipsOtherActors: the cap is the planner actor's alone, so
// a reviewer and a builder take a 5000-byte prompt.
func TestPlannerSeedCapSkipsOtherActors(t *testing.T) {
	t.Parallel()

	big := strings.Repeat("x", 5000)
	reviewer := plannerSeedRuntime(t, "reviewer-bind", "reviewer")
	if _, err := Send(context.Background(), reviewer, "reviewer-bind", writePlan(t, big), SendOptions{}); err != nil {
		t.Fatalf("Send(5000 bytes to a reviewer): %v", err)
	}
	builder := plannerSeedRuntime(t, "builder-bind", "")
	if _, err := Send(context.Background(), builder, "builder-bind", writePlan(t, big), SendOptions{}); err != nil {
		t.Fatalf("Send(5000 bytes to a builder): %v", err)
	}
}

// TestPlannerSeedCapDryRunRefuses: the check lives in the read-only preflight,
// so a dry run refuses with identically no state change.
func TestPlannerSeedCapDryRunRefuses(t *testing.T) {
	t.Parallel()

	rt := plannerSeedRuntime(t, "planner-bind", "planner")
	big := writePlan(t, strings.Repeat("x", 4097))

	_, dryErr := SendDryRun(context.Background(), rt, "planner-bind", big, SendOptions{})
	if dryErr == nil {
		t.Fatal("SendDryRun(4097 bytes to a planner) = nil, want the cap refusal")
	}
	_, sendErr := Send(context.Background(), rt, "planner-bind", big, SendOptions{})
	if sendErr == nil || sendErr.Error() != dryErr.Error() {
		t.Errorf("SendDryRun refusal %q, Send refusal %q; want the same", dryErr, sendErr)
	}
}

// TestSendRefusesStoredTierAboveMaxWithoutAllowYolo pins that a stored tier
// above max_tier never launches without the explicit allowance: the no-flag
// send refuses from the read-only preflight, stages nothing and starts
// nothing, and only the send that carries the allowance launches, at the
// stored tier.
func TestSendRefusesStoredTierAboveMaxWithoutAllowYolo(t *testing.T) {
	t.Parallel()

	fr := newFakeRunner()
	rt := newRuntime(t)
	rt.Runner = fr
	b := seedOverCapClaude(t, rt)

	src := writePlan(t, "# over cap")
	if _, err := Send(context.Background(), rt, "over-cap", src, SendOptions{}); !errors.Is(err, resolve.ErrTierAboveMax) {
		t.Fatalf("Send without --allow-yolo = %v, want errors.Is(..., resolve.ErrTierAboveMax)", err)
	}
	if len(fr.specs) != 0 {
		t.Errorf("the refused send started %d processes, want none", len(fr.specs))
	}
	if _, err := os.Stat(rt.Store.PromptPath("over-cap", b.Round)); !os.IsNotExist(err) {
		t.Errorf("the refused send staged a plan at %s (stat err = %v), want nothing staged", rt.Store.PromptPath("over-cap", b.Round), err)
	}

	if _, err := Send(context.Background(), rt, "over-cap", src, SendOptions{AllowYolo: true}); err != nil {
		t.Fatalf("Send with --allow-yolo: %v", err)
	}
	if len(fr.specs) != 1 {
		t.Fatalf("the allowance send started %d processes, want exactly 1", len(fr.specs))
	}
	if !argvHasFlag(fr.specs[0].Argv, "--dangerously-skip-permissions") {
		t.Errorf("argv = %v, want --dangerously-skip-permissions", fr.specs[0].Argv)
	}
}

// TestAMissingPlanFileIsAUsageError pins that a --file the caller named which
// does not exist is refused as the caller's own argument: the class is
// refusal.ErrBadInput, which the CLI maps to usage with `relevo help`, and the message
// names the path so the reader can see which one was read. As an internal
// failure a mistyped path would read as a relevo bug instead of a caller typo.
//
// The read must stay wrapped so the error unwraps to refusal.ErrBadInput
// and the message leads with --file.
func TestAMissingPlanFileIsAUsageError(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "no-such-dir", "plan.md")
	_, err := readPromptFile(missing)
	if err == nil {
		t.Fatalf("readPromptFile(%q) = nil, want a refusal", missing)
	}
	if !errors.Is(err, refusal.ErrBadInput) {
		t.Fatalf("err = %v, want it to unwrap to refusal.ErrBadInput", err)
	}
	if !strings.Contains(err.Error(), missing) {
		t.Errorf("message %q must name the path it could not read", err.Error())
	}
	if !strings.Contains(err.Error(), "--file") {
		t.Errorf("message %q must name the flag that carried it", err.Error())
	}

	// A readable path is still the plan's bytes, unchanged.
	dir := t.TempDir()
	path := filepath.Join(dir, "plan.md")
	if err := os.WriteFile(path, []byte("do it"), 0o644); err != nil {
		t.Fatal(err)
	}
	body, err := readPromptFile(path)
	if err != nil {
		t.Fatalf("readPromptFile(present): %v", err)
	}
	if string(body) != "do it" {
		t.Errorf("body = %q, want %q", body, "do it")
	}
}

// TestSendRefusesAMissingPlanFileAsUsage pins the same refusal at the seam the
// CLI reaches: Send and SendDryRun both read the plan through this preflight,
// and neither may return an error the CLI cannot classify as usage.
func TestSendRefusesAMissingPlanFileAsUsage(t *testing.T) {
	t.Parallel()

	rt, _ := seedBound(t)
	missing := filepath.Join(t.TempDir(), "no-such-plan.md")

	if _, err := Send(context.Background(), rt, "webshop", missing, SendOptions{Defer: true}); !errors.Is(err, refusal.ErrBadInput) {
		t.Errorf("Send(missing) = %v, want refusal.ErrBadInput", err)
	}
	if _, err := SendDryRun(context.Background(), rt, "webshop", missing, SendOptions{}); !errors.Is(err, refusal.ErrBadInput) {
		t.Errorf("SendDryRun(missing) = %v, want refusal.ErrBadInput", err)
	}
}

// TestSendRefusesASymlinkedPlanFile pins that a local send does not follow a
// symlink planted at the round's plan path: the write is refused under the
// store lock, so nothing is recorded, the binding keeps active with no
// process, and the link's target stays byte-identical.
func TestSendRefusesASymlinkedPlanFile(t *testing.T) {
	t.Parallel()

	rt, _ := seedBound(t)
	sentinel := filepath.Join(t.TempDir(), "sentinel")
	if err := os.WriteFile(sentinel, []byte("sentinel"), 0o644); err != nil {
		t.Fatal(err)
	}
	planPath := rt.Store.PromptPath("webshop", 1)
	if err := os.Symlink(sentinel, planPath); err != nil {
		t.Fatal(err)
	}

	_, err := Send(context.Background(), rt, "webshop", writePlan(t, "do it"), SendOptions{Defer: true})
	if err == nil || !strings.Contains(err.Error(), "stage plan") {
		t.Fatalf("Send = %v, want an error containing stage plan", err)
	}

	got, err := os.ReadFile(sentinel)
	if err != nil {
		t.Fatalf("ReadFile(sentinel): %v", err)
	}
	if string(got) != "sentinel" {
		t.Errorf("sentinel = %q, want it byte-identical", got)
	}
	fi, err := os.Lstat(planPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("plan path is no longer a symlink: mode = %v", fi.Mode())
	}

	entries, err := rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	if len(entries) != 1 || entries[0].Kind != store.KindPick {
		t.Errorf("log = %+v, want exactly Bind's pick entry", entries)
	}
	b, err := rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if b.State != store.StateActive || b.Builder.PID != 0 {
		t.Errorf("binding = state %s pid %d, want active with no process", b.State, b.Builder.PID)
	}
}

// TestSendReplacesAnExistingPlanFile pins that a resend into a round that
// already holds a plan replaces it in place: the path stays a regular file
// holding the new body, which an exclusive create alone would refuse.
func TestSendReplacesAnExistingPlanFile(t *testing.T) {
	t.Parallel()

	rt, _ := seedBound(t)
	planPath := rt.Store.PromptPath("webshop", 1)
	if err := os.WriteFile(planPath, []byte("old plan"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "do it"), SendOptions{Defer: true}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	got, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "do it" {
		t.Errorf("plan = %q, want the new body", got)
	}
	fi, err := os.Lstat(planPath)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() {
		t.Errorf("plan path mode = %v, want a regular file", fi.Mode())
	}
}

// TestSendPreflightClaudeArgvChainReadGrant pins the argv a claude chain
// member gets: one more --allowedTools rule covering the chain's staged
// inputs. A non-member gets nothing, yolo gets nothing, and a codex member's
// argv is byte-identical to a non-member's, because the grant is claude's
// permission syntax only.
func TestSendPreflightClaudeArgvChainReadGrant(t *testing.T) {
	t.Parallel()

	rt := newRuntime(t)
	rt.Runner = newFakeRunner()

	for _, name := range []string{"member", "outsider"} {
		if _, err := Bind(context.Background(), rt, BindOptions{
			Name: name, Candidate: testClaudeRef, Tier: "read", MasterMindID: testMasterMindName, CWD: t.TempDir(),
		}); err != nil {
			t.Fatalf("Bind(%s): %v", name, err)
		}
	}
	// A halted chain hands its member back, so the dry run is not refused.
	row := db.ChainRow{
		ID: db.NewID(), Name: "ch-1", Status: string(chain.StatusHalted),
		Phase: "build", Step: "building", Plan: 1, Plans: 1, Builder: "member",
		CreatedAt: baseTime, UpdatedAt: baseTime,
	}
	mb, err := rt.Store.Load("member")
	if err != nil {
		t.Fatalf("Load(member): %v", err)
	}
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		return tx.CreateChain(row, []store.Binding{mb})
	}); err != nil {
		t.Fatalf("CreateChain: %v", err)
	}

	wantRule := "--allowedTools=Read(/" + rt.Store.ChainDir("ch-1") + "/**)"
	hasRule := func(argv []string, rule string) bool {
		for _, a := range argv {
			if a == rule {
				return true
			}
		}
		return false
	}

	planFile := writePlan(t, "# test plan")
	pfMember, err := sendPreflight(context.Background(), rt, "member", planFile, SendOptions{})
	if err != nil {
		t.Fatalf("sendPreflight member: %v", err)
	}
	if !hasRule(pfMember.argv, wantRule) {
		t.Errorf("chain member argv want %q, got %v", wantRule, pfMember.argv)
	}
	// The prompt-file rule must survive alongside it.
	promptRule := "--allowedTools=Read(/" + rt.Store.PromptPath("member", mb.Round) + ")"
	if !hasRule(pfMember.argv, promptRule) {
		t.Errorf("chain member argv must keep %q, got %v", promptRule, pfMember.argv)
	}

	pfOutsider, err := sendPreflight(context.Background(), rt, "outsider", planFile, SendOptions{})
	if err != nil {
		t.Fatalf("sendPreflight outsider: %v", err)
	}
	if hasRule(pfOutsider.argv, wantRule) {
		t.Errorf("non-chain binding argv must not contain %q: %v", wantRule, pfOutsider.argv)
	}

	pfYolo, err := sendPreflight(context.Background(), rt, "member", planFile, SendOptions{Tier: "yolo", AllowYolo: true})
	if err != nil {
		t.Fatalf("sendPreflight member yolo: %v", err)
	}
	for _, a := range pfYolo.argv {
		if strings.HasPrefix(a, "--allowedTools=") {
			t.Errorf("chain member at yolo argv must not contain %q: %v", a, pfYolo.argv)
		}
	}
}

// TestSendPreflightCodexMemberArgvUnchanged proves the grant is claude-only: a
// codex candidate that is a chain member renders exactly the argv it renders
// when it is in no chain.
func TestSendPreflightCodexMemberArgvUnchanged(t *testing.T) {
	t.Parallel()

	const codexJSON = `[{"harness":"codex","provider":"test","model":"m","roles":["builder"]}]`
	rt := newRuntime(t)
	rt.Runner = newFakeRunner()
	rt.Candidates = candidateSet(t, codexJSON)

	for _, name := range []string{"cx-member", "cx-outsider"} {
		if _, err := Bind(context.Background(), rt, BindOptions{
			Name: name, Candidate: "codex/test/m", Tier: "edit", MasterMindID: testMasterMindName, CWD: t.TempDir(),
		}); err != nil {
			t.Fatalf("Bind(%s): %v", name, err)
		}
	}
	row := db.ChainRow{
		ID: db.NewID(), Name: "cx-ch", Status: string(chain.StatusHalted),
		Phase: "build", Step: "building", Plan: 1, Plans: 1, Builder: "cx-member",
		CreatedAt: baseTime, UpdatedAt: baseTime,
	}
	mb, err := rt.Store.Load("cx-member")
	if err != nil {
		t.Fatalf("Load(cx-member): %v", err)
	}
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		return tx.CreateChain(row, []store.Binding{mb})
	}); err != nil {
		t.Fatalf("CreateChain: %v", err)
	}

	planFile := writePlan(t, "# test plan")
	pfMember, err := sendPreflight(context.Background(), rt, "cx-member", planFile, SendOptions{})
	if err != nil {
		t.Fatalf("sendPreflight cx-member: %v", err)
	}
	pfOutsider, err := sendPreflight(context.Background(), rt, "cx-outsider", planFile, SendOptions{})
	if err != nil {
		t.Fatalf("sendPreflight cx-outsider: %v", err)
	}
	for _, a := range pfMember.argv {
		if strings.HasPrefix(a, "--allowedTools=") || strings.Contains(a, ".chains") {
			t.Errorf("codex member argv must carry no claude grant, got %q in %v", a, pfMember.argv)
		}
	}
	if len(pfMember.argv) != len(pfOutsider.argv) {
		t.Errorf("codex member argv length %d, outsider %d: the grant must not change codex",
			len(pfMember.argv), len(pfOutsider.argv))
	}
}
