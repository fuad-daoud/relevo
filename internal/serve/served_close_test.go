package serve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
)

// stubGit is the git seam CloseServedRound needs: RefSHA, Dirty,
// SnapshotTree, CommitTree and UpdateRef, with error injection per method for
// the failure paths. Every other method reaches the embedded nil interface
// and panics, so a test that touches more of the seam fails loudly.
type stubGit struct {
	relevo.Git
	calls         int
	refSHA        map[string]string
	refSHAErr     error
	dirty         bool
	dirtyErr      error
	snapshotTree  string
	snapshotErr   error
	commitSHA     string
	commitErr     error
	updateErr     error
	snapshotCalls int
	commitCalls   int
	updateCalls   int
}

func (g *stubGit) RefSHA(ctx context.Context, dir, ref string) (string, bool, error) {
	dbtest.TxLint()
	g.calls++
	if g.refSHAErr != nil {
		return "", false, g.refSHAErr
	}
	if g.refSHA != nil {
		sha, ok := g.refSHA[ref]
		return sha, ok, nil
	}
	return "fakerefsha", true, nil
}

func (g *stubGit) Dirty(ctx context.Context, dir string) (bool, error) {
	dbtest.TxLint()
	g.calls++
	if g.dirtyErr != nil {
		return false, g.dirtyErr
	}
	return g.dirty, nil
}

func (g *stubGit) SnapshotTree(ctx context.Context, dir string) (string, error) {
	dbtest.TxLint()
	g.calls++
	g.snapshotCalls++
	if g.snapshotErr != nil {
		return "", g.snapshotErr
	}
	return g.snapshotTree, nil
}

func (g *stubGit) CommitTree(ctx context.Context, dir, tree, parent, message string) (string, error) {
	dbtest.TxLint()
	g.calls++
	g.commitCalls++
	if g.commitErr != nil {
		return "", g.commitErr
	}
	if g.commitSHA != "" {
		return g.commitSHA, nil
	}
	return "fakecommit", nil
}

func (g *stubGit) UpdateRef(ctx context.Context, dir, ref, newSHA, oldSHA string) error {
	dbtest.TxLint()
	g.calls++
	g.updateCalls++
	return g.updateErr
}

// closingRuntime is a runtime whose store holds b as it was before the close: the refs
// that keep a round are named by the record it has there.
func closingRuntime(t *testing.T, g relevo.Git, b store.Binding) relevo.Runtime {
	t.Helper()
	st := store.NewShared(t.TempDir(), b.Owner, testServeDB(t))
	b.CWD = t.TempDir()
	if err := st.Save(b); err != nil {
		t.Fatalf("save %s: %v", b.Name, err)
	}
	return relevo.Runtime{Git: g, Store: st}
}

func TestCloseServedRoundClean(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := git.NewClient("git", 5*time.Second, git.DefaultMaxPatchBytes)

	bare := t.TempDir()
	runGit(t, bare, "init", "--bare")

	seedDir := t.TempDir()
	runGit(t, seedDir, "clone", bare, ".")
	if err := os.WriteFile(filepath.Join(seedDir, "file.txt"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, seedDir, "add", "file.txt")
	runGit(t, seedDir, "commit", "-m", "init")
	runGit(t, seedDir, "push", "origin", "HEAD:refs/heads/relevo/api")

	branchHead := strings.TrimSpace(runGit(t, bare, "rev-parse", "refs/heads/relevo/api"))

	wt := t.TempDir()
	runGit(t, bare, "worktree", "add", wt, "refs/heads/relevo/api")

	b := store.Binding{
		Name:     "api",
		Owner:    "client1",
		Branch:   "relevo/api",
		Worktree: wt,
		Round:    2, // queueReport already advanced Round from 1 to 2
		Serve: &store.ServeFacts{
			BareRepo: bare,
		},
	}

	rt := closingRuntime(t, client, b)
	res := CloseServedRound(ctx, rt, b)
	if res.Serve.ClosedRound != 1 {
		t.Fatalf("ClosedRound: got %d, want 1", res.Serve.ClosedRound)
	}
	if res.Serve.ResultCommit != branchHead {
		t.Fatalf("ResultCommit: got %q, want %q", res.Serve.ResultCommit, branchHead)
	}
	if res.Serve.DirtyCommit != "" {
		t.Fatalf("DirtyCommit on clean worktree: got %q, want empty", res.Serve.DirtyCommit)
	}

	// Side ref must not exist
	sideSHA, ok, err := client.RefSHA(ctx, bare, "refs/relevo/api/round-1")
	if err != nil || ok {
		t.Fatalf("side ref exists on clean worktree: sha=%q, ok=%v, err=%v", sideSHA, ok, err)
	}

	// Branch must be unchanged
	headAfter, ok, err := client.RefSHA(ctx, bare, "refs/heads/relevo/api")
	if err != nil || !ok || headAfter != branchHead {
		t.Fatalf("branch changed: got %q, want %q", headAfter, branchHead)
	}
}

func TestCloseServedRoundDirty(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := git.NewClient("git", 5*time.Second, git.DefaultMaxPatchBytes)

	bare := t.TempDir()
	runGit(t, bare, "init", "--bare")

	seedDir := t.TempDir()
	runGit(t, seedDir, "clone", bare, ".")
	if err := os.WriteFile(filepath.Join(seedDir, "file.txt"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, seedDir, "add", "file.txt")
	runGit(t, seedDir, "commit", "-m", "init")
	runGit(t, seedDir, "push", "origin", "HEAD:refs/heads/relevo/api")

	branchHead := strings.TrimSpace(runGit(t, bare, "rev-parse", "refs/heads/relevo/api"))

	wt := t.TempDir()
	runGit(t, bare, "worktree", "add", wt, "refs/heads/relevo/api")

	// Make worktree dirty with an untracked file
	if err := os.WriteFile(filepath.Join(wt, "dirty.txt"), []byte("dirty work\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	b := store.Binding{
		Name:     "api",
		Owner:    "client1",
		Branch:   "relevo/api",
		Worktree: wt,
		Round:    2,
		Serve: &store.ServeFacts{
			BareRepo: bare,
		},
	}

	rt := closingRuntime(t, client, b)
	res := CloseServedRound(ctx, rt, b)
	if res.Serve.ClosedRound != 1 {
		t.Fatalf("ClosedRound: got %d, want 1", res.Serve.ClosedRound)
	}
	if res.Serve.ResultCommit != branchHead {
		t.Fatalf("ResultCommit: got %q, want %q", res.Serve.ResultCommit, branchHead)
	}
	if res.Serve.DirtyCommit == "" {
		t.Fatal("DirtyCommit is empty on dirty worktree")
	}

	// Side ref must exist in bare repo and equal DirtyCommit
	sideSHA, ok, err := client.RefSHA(ctx, bare, "refs/relevo/api/round-1")
	if err != nil || !ok {
		t.Fatalf("side ref missing: ok=%v, err=%v", ok, err)
	}
	if sideSHA != res.Serve.DirtyCommit {
		t.Fatalf("side ref %q != DirtyCommit %q", sideSHA, res.Serve.DirtyCommit)
	}

	// Side ref parent must be branch head
	parent := strings.TrimSpace(runGit(t, bare, "rev-parse", sideSHA+"^"))
	if parent != branchHead {
		t.Fatalf("side ref parent %q != branchHead %q", parent, branchHead)
	}

	// Branch must be unchanged
	headAfter, ok, err := client.RefSHA(ctx, bare, "refs/heads/relevo/api")
	if err != nil || !ok || headAfter != branchHead {
		t.Fatalf("branch changed: got %q, want %q", headAfter, branchHead)
	}
}

func TestCloseServedRoundGitFailureKeepsFacts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	fGit := &stubGit{
		refSHA: map[string]string{
			"refs/heads/relevo/api": "commit123",
		},
		dirtyErr: errors.New("dirty failure"),
	}

	b := store.Binding{
		Name:     "api",
		Owner:    "client1",
		Branch:   "relevo/api",
		Worktree: "/tmp/fake-wt",
		Round:    2,
		Serve: &store.ServeFacts{
			BareRepo:     "/tmp/fake-bare",
			ClosedRound:  0,
			ResultCommit: "old-head",
			DirtyCommit:  "",
		},
	}

	// Must not panic, and must leave facts unchanged
	rt := closingRuntime(t, fGit, b)
	res := CloseServedRound(ctx, rt, b)
	if res.Serve.ClosedRound != 0 {
		t.Fatalf("ClosedRound changed on git error: got %d, want 0", res.Serve.ClosedRound)
	}
	if res.Serve.ResultCommit != "old-head" {
		t.Fatalf("ResultCommit changed on git error: got %q, want old-head", res.Serve.ResultCommit)
	}
	if res.Serve.DirtyCommit != "" {
		t.Fatalf("DirtyCommit changed on git error: got %q, want empty", res.Serve.DirtyCommit)
	}
}

// TestCloseServedRoundRecordsABranchlessReader pins the branchless close: a
// reader with no branch records ClosedRound with no git call and no git facts,
// while the writer path is unchanged.
func TestCloseServedRoundRecordsABranchlessReader(t *testing.T) {
	t.Parallel()

	fg := &stubGit{}
	reader := store.Binding{
		Name: "shop-rev", Owner: "alice", CWD: "/build/shop", Round: 2,
		Shape: store.ShapeReader, Serve: &store.ServeFacts{BareRepo: "/bare/shop.git"},
	}
	got := CloseServedRound(context.Background(), closingRuntime(t, fg, reader), reader)
	if got.Serve.ClosedRound != 1 {
		t.Errorf("reader ClosedRound = %d, want 1", got.Serve.ClosedRound)
	}
	if got.Serve.ResultCommit != "" || got.Serve.DirtyCommit != "" {
		t.Errorf("reader result/dirty = %q/%q, want both empty", got.Serve.ResultCommit, got.Serve.DirtyCommit)
	}
	if fg.calls != 0 {
		t.Errorf("git calls = %d, want none for a branchless reader", fg.calls)
	}

	writer := store.Binding{
		Name: "shop", Owner: "alice", CWD: "/build/shop", Worktree: "/build/shop",
		Branch: "relevo/shop", Round: 2, Shape: store.ShapeWriter,
		Serve: &store.ServeFacts{BareRepo: "/bare/shop.git"},
	}
	gotWriter := CloseServedRound(context.Background(), closingRuntime(t, fg, writer), writer)
	if gotWriter.Serve.ClosedRound != 1 || gotWriter.Serve.ResultCommit != "fakerefsha" {
		t.Errorf("writer close = closed %d result %q, want 1/fakerefsha", gotWriter.Serve.ClosedRound, gotWriter.Serve.ResultCommit)
	}
	if fg.calls == 0 {
		t.Error("the writer's close must have made a git call")
	}
}

// TestCloseServedRoundRecordsCost pins the cost hook: closing a round with a
// measured burst writes one sample to the cost file, and closing the same
// round again leaves exactly one sample behind.
func TestCloseServedRoundRecordsCost(t *testing.T) {
	t.Parallel()

	env := setupTestEnv(t)
	ctx := context.Background()
	repoID := strings.Repeat("a", 64)
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	burst, base := int64(2<<30), int64(1<<30)

	rt := env.runtime(t)
	b := store.Binding{
		Name:     "api",
		Owner:    string(env.id),
		CWD:      t.TempDir(),
		Branch:   "relevo/api",
		Worktree: "/fake/wt",
		Round:    2,
		Serve:    &store.ServeFacts{BareRepo: "/fake/bare", RepoID: repoID},
	}
	if err := rt.Store.Save(b); err != nil {
		t.Fatalf("save: %v", err)
	}
	start := at.Add(-time.Hour)
	stall := int64(1620000000)
	wantCPU := int64(2350)
	if err := rt.Store.AppendLog("api", store.LogEntry{
		Round: 1, Direction: store.DirToBuilder, Kind: store.KindPrompt,
		TS: start,
	}); err != nil {
		t.Fatalf("append prompt: %v", err)
	}
	if err := rt.Store.AppendLog("api", store.LogEntry{
		Round: 1, Direction: store.DirToMasterMind, Kind: store.KindReport,
		TS: at, Rusage: &store.Rusage{
			BaseBytes: &base, BurstBytes: &burst,
			CPUMS: 6840000, CPUSomeUsec: &stall,
		},
	}); err != nil {
		t.Fatalf("append log: %v", err)
	}

	costRoot := t.TempDir()
	costRT := relevo.Runtime{Git: &stubGit{}, Store: rt.Store, CostRoot: costRoot}

	res := CloseServedRound(ctx, costRT, b)
	if res.Serve.ClosedRound != 1 || res.Serve.ResultCommit != "fakerefsha" {
		t.Fatalf("close = closed %d result %q, want 1/fakerefsha",
			res.Serve.ClosedRound, res.Serve.ResultCommit)
	}
	readSample := func() costFile {
		t.Helper()
		cf, err := loadCostFile(costFilePath(costRoot, repoID, "builder"))
		if err != nil {
			t.Fatalf("load cost file: %v", err)
		}
		return cf
	}
	cf := readSample()
	if cf.LastRound != 1 || len(cf.Samples) != 1 {
		t.Fatalf("cost file = last %d samples %d, want 1 and 1", cf.LastRound, len(cf.Samples))
	}
	if cf.Samples[0].Base != base || cf.Samples[0].Burst != burst || cf.Samples[0].Binding != string(env.id)+"/api" || cf.Samples[0].Round != 1 || !cf.Samples[0].At.Equal(at) {
		t.Fatalf("sample = %+v, want base %d burst %d at %v", cf.Samples[0], base, burst, at)
	}
	if cf.Samples[0].CPUWant == nil || *cf.Samples[0].CPUWant != wantCPU {
		t.Fatalf("sample CPUWant = %v, want %d", cf.Samples[0].CPUWant, wantCPU)
	}
	if cf.Samples[0].Burst != burst {
		t.Fatalf("sample Burst = %d, want %d", cf.Samples[0].Burst, burst)
	}

	again := CloseServedRound(ctx, costRT, res)
	if again.Serve.ClosedRound != 1 {
		t.Fatalf("second close = closed %d, want 1", again.Serve.ClosedRound)
	}
	if cf := readSample(); cf.LastRound != 1 || len(cf.Samples) != 1 {
		t.Fatalf("after retry: last %d samples %d, want 1 and 1", cf.LastRound, len(cf.Samples))
	}

	b2 := res
	b2.Round = 3
	round2Start := at.Add(30 * time.Minute)
	round2At := at.Add(90 * time.Minute)
	if err := rt.Store.AppendLog("api", store.LogEntry{
		Round: 2, Direction: store.DirToBuilder, Kind: store.KindPrompt,
		TS: round2Start,
	}); err != nil {
		t.Fatalf("append round 2 prompt: %v", err)
	}
	if err := rt.Store.AppendLog("api", store.LogEntry{
		Round: 2, Direction: store.DirToMasterMind, Kind: store.KindReport,
		TS: round2At, Rusage: &store.Rusage{
			BaseBytes: &base, BurstBytes: &burst,
			CPUMS: 6840000,
		},
	}); err != nil {
		t.Fatalf("append round 2 report: %v", err)
	}
	res2 := CloseServedRound(ctx, costRT, b2)
	if res2.Serve.ClosedRound != 2 {
		t.Fatalf("second close = closed %d, want 2", res2.Serve.ClosedRound)
	}
	cf2 := readSample()
	if len(cf2.Samples) != 2 {
		t.Fatalf("after round 2: samples = %d, want 2", len(cf2.Samples))
	}
	if cf2.Samples[1].CPUWant != nil {
		t.Fatalf("round 2 sample CPUWant = %v, want nil", cf2.Samples[1].CPUWant)
	}
	if cf2.Samples[1].Burst != burst {
		t.Fatalf("round 2 sample Burst = %d, want %d", cf2.Samples[1].Burst, burst)
	}
}

// TestCloseServedRoundBranchlessReaderRecordsCost pins the branchless cost
// path: a reader close with no branch still records the round's burst, since
// the hook runs on the round facts rather than the git facts.
func TestCloseServedRoundBranchlessReaderRecordsCost(t *testing.T) {
	t.Parallel()

	env := setupTestEnv(t)
	ctx := context.Background()
	repoID := strings.Repeat("a", 64)
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	burst, base := int64(2<<30), int64(1<<30)

	rt := env.runtime(t)
	b := store.Binding{
		Name:  "api",
		Owner: string(env.id),
		CWD:   "/build/shop",
		Round: 2,
		Shape: store.ShapeReader,
		Serve: &store.ServeFacts{BareRepo: "/bare/shop.git", RepoID: repoID},
	}
	if err := rt.Store.Save(b); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := rt.Store.AppendLog("api", store.LogEntry{
		Round: 1, Direction: store.DirToMasterMind, Kind: store.KindReport,
		TS: at, Rusage: &store.Rusage{BaseBytes: &base, BurstBytes: &burst},
	}); err != nil {
		t.Fatalf("append log: %v", err)
	}

	costRoot := t.TempDir()
	costRT := relevo.Runtime{Git: &stubGit{}, Store: rt.Store, CostRoot: costRoot}

	res := CloseServedRound(ctx, costRT, b)
	if res.Serve.ClosedRound != 1 {
		t.Fatalf("ClosedRound: got %d, want 1", res.Serve.ClosedRound)
	}
	cf, err := loadCostFile(costFilePath(costRoot, repoID, "builder"))
	if err != nil {
		t.Fatalf("load cost file: %v", err)
	}
	if cf.LastRound != 1 || len(cf.Samples) != 1 {
		t.Fatalf("cost file = last %d samples %d, want 1 and 1", cf.LastRound, len(cf.Samples))
	}
	want := costSample{Base: base, Burst: burst, Binding: string(env.id) + "/api", Round: 1, At: at}
	if cf.Samples[0] != want {
		t.Fatalf("sample = %+v, want base %d burst %d at %v", cf.Samples[0], base, burst, at)
	}
}

// TestCloseServedRoundGitFailureRecordsNoCost pins the dirty-check failure's
// exclusion: a close that cannot stamp its facts records no cost, since the
// hook runs only after the facts land.
func TestCloseServedRoundGitFailureRecordsNoCost(t *testing.T) {
	t.Parallel()

	env := setupTestEnv(t)
	ctx := context.Background()
	repoID := strings.Repeat("a", 64)
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	burst, base := int64(2<<30), int64(1<<30)

	rt := env.runtime(t)
	b := store.Binding{
		Name:     "api",
		Owner:    string(env.id),
		CWD:      "/build/shop",
		Branch:   "relevo/api",
		Worktree: "/tmp/fake-wt",
		Round:    2,
		Serve: &store.ServeFacts{
			BareRepo:     "/fake/bare",
			RepoID:       repoID,
			ClosedRound:  0,
			ResultCommit: "old-head",
			DirtyCommit:  "",
		},
	}
	if err := rt.Store.Save(b); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := rt.Store.AppendLog("api", store.LogEntry{
		Round: 1, Direction: store.DirToMasterMind, Kind: store.KindReport,
		TS: at, Rusage: &store.Rusage{BaseBytes: &base, BurstBytes: &burst},
	}); err != nil {
		t.Fatalf("append log: %v", err)
	}

	costRoot := t.TempDir()
	fGit := &stubGit{
		refSHA: map[string]string{
			"refs/heads/relevo/api": "commit123",
		},
		dirtyErr: errors.New("dirty failure"),
	}
	costRT := relevo.Runtime{Git: fGit, Store: rt.Store, CostRoot: costRoot}

	res := CloseServedRound(ctx, costRT, b)
	if res.Serve.ClosedRound != 0 {
		t.Fatalf("ClosedRound changed on git error: got %d, want 0", res.Serve.ClosedRound)
	}
	if _, err := os.Stat(costFilePath(costRoot, repoID, "builder")); !os.IsNotExist(err) {
		t.Fatalf("cost file exists after git failure: err=%v", err)
	}
}

// TestCloseServedRoundCostFailureKeepsFacts pins the hook's warn-only rule: a
// corrupt cost file never stops the close from stamping its facts.
func TestCloseServedRoundCostFailureKeepsFacts(t *testing.T) {
	t.Parallel()

	env := setupTestEnv(t)
	ctx := context.Background()
	repoID := strings.Repeat("a", 64)

	bare := t.TempDir()
	runGit(t, bare, "init", "--bare")

	seedDir := t.TempDir()
	runGit(t, seedDir, "clone", bare, ".")
	if err := os.WriteFile(filepath.Join(seedDir, "file.txt"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, seedDir, "add", "file.txt")
	runGit(t, seedDir, "commit", "-m", "init")
	runGit(t, seedDir, "push", "origin", "HEAD:refs/heads/relevo/api")

	branchHead := strings.TrimSpace(runGit(t, bare, "rev-parse", "refs/heads/relevo/api"))

	wt := t.TempDir()
	runGit(t, bare, "worktree", "add", wt, "refs/heads/relevo/api")

	burst := int64(2 << 30)
	rt := env.runtime(t)
	b := store.Binding{
		Name:     "api",
		Owner:    string(env.id),
		CWD:      wt,
		Branch:   "relevo/api",
		Worktree: wt,
		Round:    2,
		Serve: &store.ServeFacts{
			BareRepo: bare,
			RepoID:   repoID,
		},
	}
	if err := rt.Store.Save(b); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := rt.Store.AppendLog("api", store.LogEntry{
		Round: 1, Direction: store.DirToMasterMind, Kind: store.KindReport,
		TS: time.Now(), Rusage: &store.Rusage{BurstBytes: &burst},
	}); err != nil {
		t.Fatalf("append log: %v", err)
	}

	costRoot := t.TempDir()
	badPath := costFilePath(costRoot, repoID, "builder")
	if err := os.MkdirAll(filepath.Dir(badPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badPath, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	rt.CostRoot = costRoot

	res := CloseServedRound(ctx, rt, b)
	if res.Serve.ClosedRound != 1 {
		t.Fatalf("ClosedRound: got %d, want 1", res.Serve.ClosedRound)
	}
	if res.Serve.ResultCommit != branchHead {
		t.Fatalf("ResultCommit: got %q, want %q", res.Serve.ResultCommit, branchHead)
	}
	if res.Serve.DirtyCommit != "" {
		t.Fatalf("DirtyCommit on clean worktree: got %q, want empty", res.Serve.DirtyCommit)
	}
}

// TestRuntimeAtWiresCloseServedRound pins the served-close hook: every owner
// runtime carries the serve implementation, so a hook nobody fills can never
// reach production silently.
func TestRuntimeAtWiresCloseServedRound(t *testing.T) {
	root := t.TempDir()
	s, err := New(Config{DB: testServeDB(t), Root: root, Now: time.Now})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	trackTmpRoot(t, s, filepath.Join(root, "bindings", "aaa"))
	rt := s.runtimeAt(filepath.Join(root, "bindings", "aaa"))
	if rt.CloseServedRound == nil {
		t.Fatal("CloseServedRound is nil: owner runtimes must serve the close")
	}
	if rt.CostRoot != root {
		t.Fatalf("CostRoot = %q, want %q", rt.CostRoot, root)
	}
}

// TestRuntimeAtWiresRoundBurst pins the served MemoryHigh seam: a role with
// learned history runs under half again its p90 burst, so only a runaway
// round is throttled; a role with too little history runs under none, since a
// guessed ceiling below the real peak only stalls the round. A runtime with
// no seam carries a nil one, which scopeFor reads as no MemoryHigh (pinned on
// the relevo side).
func TestRuntimeAtWiresRoundBurst(t *testing.T) {
	t.Parallel()

	set, err := builderCandidateSet(t)
	if err != nil {
		t.Fatal(err)
	}
	reg := plannerAdmitRegistry(t, set)
	repo := strings.Repeat("f", 64)
	thin := strings.Repeat("1", 64)
	root := t.TempDir()
	for round := 1; round <= 10; round++ {
		s := costSample{Base: int64(round) << 20, Burst: int64(round) << 30}
		if _, err := appendCostSample(root, repo, "builder", "o/b", round, s); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	for round := 1; round < seatMinSamples; round++ {
		if _, err := appendCostSample(root, thin, "builder", "o/t", round, costSample{Base: 1 << 20, Burst: 8 << 30}); err != nil {
			t.Fatalf("append thin: %v", err)
		}
	}
	s, err := New(Config{DB: testServeDB(t), Root: root, Now: time.Now, Registry: reg})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	trackTmpRoot(t, s, filepath.Join(root, "bindings", "aaa"))
	rt := s.runtimeAt(filepath.Join(root, "bindings", "aaa"))
	if rt.RoundBurst == nil {
		t.Fatal("RoundBurst is nil: owner runtimes must serve the burst")
	}
	bind := func(role, repoID string) store.Binding {
		return store.Binding{Name: "x", Role: role, Serve: &store.ServeFacts{RepoID: repoID}}
	}
	if got, ok := rt.RoundBurst(bind("", repo)); !ok || got != 9<<30+9<<29 {
		t.Errorf("learned: RoundBurst = %d, %v; want 1.5 x the p90 9GiB = %d, true", got, ok, int64(9<<30+9<<29))
	}
	for _, tc := range []struct {
		name string
		b    store.Binding
	}{
		{"no history", bind("", strings.Repeat("0", 64))},
		{"thin history", bind("", thin)},
		{"no serve facts", store.Binding{Name: "x"}},
	} {
		if got, ok := rt.RoundBurst(tc.b); ok || got != 0 {
			t.Errorf("%s: RoundBurst = %d, %v; want 0, false (no MemoryHigh until learned)", tc.name, got, ok)
		}
	}
	if (relevo.Runtime{}).RoundBurst != nil {
		t.Error("zero Runtime RoundBurst != nil: local rounds must carry no burst seam")
	}
	if rt.RoundCPUSize == nil {
		t.Fatal("RoundCPUSize is nil: owner runtimes must serve the learned size")
	}
	// The samples carry no CPU data, so the history is too short to learn
	// from and the configured size stays.
	if got, ok := rt.RoundCPUSize(bind("", repo)); ok || got != 0 {
		t.Errorf("RoundCPUSize = %d, %v; want 0, false without CPU data", got, ok)
	}
	wantCPU := int64(2350)
	for round := 1; round <= 5; round++ {
		if _, err := appendCostSample(root, strings.Repeat("2", 64), "builder", "o/c", round,
			costSample{CPUWant: &wantCPU}); err != nil {
			t.Fatalf("append cpu: %v", err)
		}
	}
	if got, ok := rt.RoundCPUSize(bind("", strings.Repeat("2", 64))); !ok || got != 3 {
		t.Errorf("RoundCPUSize = %d, %v; want 3, true from the learned history", got, ok)
	}
	if (relevo.Runtime{}).RoundCPUSize != nil {
		t.Error("zero Runtime RoundCPUSize != nil: local rounds must carry no size seam")
	}
}

// TestRuntimeAtCarriesCPUTopology pins that the server's topology reader
// reaches every owner runtime, where the round CPU picker reads it.
func TestRuntimeAtCarriesCPUTopology(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	calls := 0
	s, err := New(Config{DB: testServeDB(t), Root: root, Now: time.Now,
		CPUTopology: func([]int) spawn.CPUTopology { calls++; return spawn.CPUTopology{} }})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	trackTmpRoot(t, s, filepath.Join(root, "bindings", "aaa"))
	rt := s.runtimeAt(filepath.Join(root, "bindings", "aaa"))
	if rt.CPUTopology == nil {
		t.Fatal("CPUTopology = nil, want the server's reader")
	}
	rt.CPUTopology(nil)
	if calls != 1 {
		t.Errorf("server reader called %d times, want 1", calls)
	}
}

func TestCloseServedRoundRecordsSameNameFromTwoOwners(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repoID := strings.Repeat("e", 64)
	costRoot := t.TempDir()
	burst, base := int64(2<<30), int64(1<<30)
	for _, owner := range []string{"owner-a", "owner-b"} {
		env := setupTestEnv(t)
		rt := env.runtime(t)
		b := store.Binding{
			Name:  "api",
			Owner: owner,
			CWD:   "/build/shop",
			Round: 2,
			Shape: store.ShapeReader,
			Serve: &store.ServeFacts{BareRepo: "/bare/shop.git", RepoID: repoID},
		}
		if err := rt.Store.Save(b); err != nil {
			t.Fatalf("save %s: %v", owner, err)
		}
		if err := rt.Store.AppendLog("api", store.LogEntry{
			Round: 1, Direction: store.DirToMasterMind, Kind: store.KindReport,
			Rusage: &store.Rusage{BaseBytes: &base, BurstBytes: &burst},
		}); err != nil {
			t.Fatalf("append log %s: %v", owner, err)
		}
		CloseServedRound(ctx, relevo.Runtime{Git: &stubGit{}, Store: rt.Store, CostRoot: costRoot}, b)
	}
	cf, err := loadCostFile(costFilePath(costRoot, repoID, "builder"))
	if err != nil {
		t.Fatalf("load cost file: %v", err)
	}
	if len(cf.Samples) != 2 {
		t.Fatalf("samples = %d, want 2: another owner's binding of the same name closed its own round", len(cf.Samples))
	}
}
