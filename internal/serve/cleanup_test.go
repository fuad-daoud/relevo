package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

func requireRefGone(t *testing.T, ctx context.Context, gc *git.Client, repo, ref string) {
	t.Helper()
	if _, ok, err := gc.RefSHA(ctx, repo, ref); err != nil || ok {
		t.Errorf("%s = (ok %v, err %v); want it gone", ref, ok, err)
	}
}

func requireRefPresent(t *testing.T, ctx context.Context, gc *git.Client, repo, ref string) {
	t.Helper()
	if _, ok, err := gc.RefSHA(ctx, repo, ref); err != nil || !ok {
		t.Errorf("%s = (ok %v, err %v); want it present", ref, ok, err)
	}
}

// requirePurged checks that nothing of the binding is on the server any more.
func requirePurged(t *testing.T, env *testEnv, recordID string) {
	t.Helper()
	rt := env.runtime(t)
	if _, err := rt.Store.Copy(recordID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("binding %s after the collection: %v, want it gone", recordID, err)
	}
	if rounds, err := rt.Store.ServedRounds(recordID); err != nil || len(rounds) != 0 {
		t.Errorf("rounds of %s = %+v, %v, want none", recordID, rounds, err)
	}
}

// TestQuiet pins that a binding is left alone while anything of it runs, or before its
// client is done with it.
func TestQuiet(t *testing.T) {
	done := func(change func(*store.Binding)) store.Binding {
		b := store.Binding{State: store.StateDone, Serve: &store.ServeFacts{ClosedRound: 1}}
		change(&b)
		return b
	}
	for name, c := range map[string]struct {
		b    store.Binding
		want bool
	}{
		"done": {done(func(*store.Binding) {}), true},
		"consult ended, check settled": {done(func(b *store.Binding) {
			b.Consults = []store.Consult{{State: store.ConsultDone}}
			b.CheckRun = &store.CheckRun{Result: "green"}
		}), true},
		"not done":        {done(func(b *store.Binding) { b.State = store.StateActive }), false},
		"not served":      {done(func(b *store.Binding) { b.Serve = nil }), false},
		"builder running": {done(func(b *store.Binding) { b.Builder.PID = 4242 }), false},
		"gate running":    {done(func(b *store.Binding) { b.GateRun = &store.GateRun{PID: 7} }), false},
		"check running":   {done(func(b *store.Binding) { b.CheckRun = &store.CheckRun{PID: 7} }), false},
		"consult running": {done(func(b *store.Binding) { b.Consults = []store.Consult{{State: store.ConsultRunning}} }), false},
	} {
		if got := quiet(c.b); got != c.want {
			t.Errorf("%s: quiet = %v, want %v", name, got, c.want)
		}
	}
}

// TestCollectSettledOnTick: the acked binding is collected (gone from List,
// worktree removed, branch and refs deleted, record archived) while the fresh
// un-acked one is untouched.
func TestCollectSettledOnTick(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	ackedBare, ackedWT := seedServedBinding(t, env, "api", store.ServeFacts{
		RepoID:      env.repoID,
		ClosedRound: 1,
	})
	freshBare, freshWT := seedServedBinding(t, env, "beta", store.ServeFacts{
		RepoID:      env.repoID,
		ClosedRound: 1,
	})

	recordID := confirmBinding(t, env, "api")

	// Run the tick two hours on, past the grace of the confirmed binding (an hour) and
	// well short of the other's (seven days).
	base := env.srv.cfg.Now
	env.srv.cfg.Now = func() time.Time { return base().Add(2 * time.Hour) }

	if err := env.srv.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}

	rt := env.runtime(t)
	bindings, err := rt.Store.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	names := map[string]bool{}
	for _, b := range bindings {
		names[b.Name] = true
	}
	if names["api"] {
		t.Error("acked binding api still in List after the tick")
	}
	if !names["beta"] {
		t.Error("fresh un-acked binding beta was collected; want it untouched")
	}

	if _, err := os.Stat(ackedWT); !os.IsNotExist(err) {
		t.Errorf("acked worktree still present (stat err = %v); want it removed", err)
	}
	requireRefGone(t, ctx, env.gitClient, ackedBare, "refs/heads/relevo/api")
	refs, err := env.gitClient.ListRefs(ctx, ackedBare, "refs/relevo/api/")
	if err != nil {
		t.Fatalf("list acked refs: %v", err)
	}
	if len(refs) != 0 {
		t.Errorf("acked refs/relevo/api/* = %v; want none", refs)
	}
	requirePurged(t, env, recordID)

	// The fresh binding keeps everything it had.
	if _, err := os.Stat(freshWT); err != nil {
		t.Errorf("fresh worktree stat = %v; want it present", err)
	}
	requireRefPresent(t, ctx, env.gitClient, freshBare, "refs/heads/relevo/beta")
	freshRefs, err := env.gitClient.ListRefs(ctx, freshBare, "refs/relevo/beta/")
	if err != nil {
		t.Fatalf("list fresh refs: %v", err)
	}
	if len(freshRefs) != 2 {
		t.Errorf("fresh refs/relevo/beta/* = %v; want the two seeded refs", freshRefs)
	}
}

// TestTeardownServedSkipsAReaderMember pins the empty-path guards: tearing a
// branchless reader down removes neither the builder's worktree nor the
// builder's branch, while the reader's own refs are still dropped.
func TestTeardownServedSkipsAReaderMember(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	bare, builderWT := seedServedBinding(t, env, "shop", store.ServeFacts{RepoID: env.repoID})

	// A reader member of the same chain: it shares the builder's tree and
	// carries no worktree and no branch of its own. Its own refs/relevo/* are
	// still its own.
	readerRef := "refs/relevo/shop-rev/out"
	if err := env.gitClient.UpdateRef(ctx, bare, readerRef, env.headSHA, ""); err != nil {
		t.Fatalf("update reader ref: %v", err)
	}
	rt := env.runtime(t)
	if err := rt.Store.Save(store.Binding{
		Name: "shop-rev", Owner: string(env.id), CWD: builderWT, Round: 1,
		Shape: store.ShapeReader,
		Serve: &store.ServeFacts{RepoID: env.repoID, BareRepo: bare},
	}); err != nil {
		t.Fatalf("save reader: %v", err)
	}
	reader, err := rt.Store.Load("shop-rev")
	if err != nil {
		t.Fatalf("load reader: %v", err)
	}

	if err := teardownServed(ctx, rt, reader); err != nil {
		t.Fatalf("teardownServed: %v", err)
	}

	if _, err := os.Stat(builderWT); err != nil {
		t.Errorf("builder worktree stat = %v, want it to survive the reader's teardown", err)
	}
	requireRefPresent(t, ctx, env.gitClient, bare, "refs/heads/relevo/shop")
	requireRefGone(t, ctx, env.gitClient, bare, readerRef)
}

func TestUnusedRepos(t *testing.T) {
	tests := []struct {
		name  string
		repos []string
		live  []store.Binding
		want  []string
	}{
		{
			name:  "repo named by live binding Serve.BareRepo is kept",
			repos: []string{"/root/repos/owner/repo1.git"},
			live: []store.Binding{
				{Name: "b1", Serve: &store.ServeFacts{BareRepo: "/root/repos/owner/repo1.git"}},
			},
			want: nil,
		},
		{
			name:  "repo named by nobody is returned",
			repos: []string{"/root/repos/owner/unused.git"},
			live: []store.Binding{
				{Name: "b1", Serve: &store.ServeFacts{BareRepo: "/root/repos/owner/repo1.git"}},
			},
			want: []string{"/root/repos/owner/unused.git"},
		},
		{
			name:  "Serve == nil with Repo set counts as reference",
			repos: []string{"/root/repos/owner/local.git"},
			live: []store.Binding{
				{Name: "b2", Repo: "/root/repos/owner/local.git"},
			},
			want: nil,
		},
		{
			name:  "path cleaning e.g. trailing slash still matches",
			repos: []string{"/root/repos/owner/repo1.git/"},
			live: []store.Binding{
				{Name: "b1", Serve: &store.ServeFacts{BareRepo: "/root/repos/owner/repo1.git"}},
			},
			want: nil,
		},
		{
			name: "input order is kept",
			repos: []string{
				"/root/repos/owner/unused-c.git",
				"/root/repos/owner/used-b.git",
				"/root/repos/owner/unused-a.git",
			},
			live: []store.Binding{
				{Name: "b1", Serve: &store.ServeFacts{BareRepo: "/root/repos/owner/used-b.git"}},
			},
			want: []string{
				"/root/repos/owner/unused-c.git",
				"/root/repos/owner/unused-a.git",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := unusedRepos(tc.repos, tc.live)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("unusedRepos() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTickPrunesAnUnusedRepo(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	ownerDir, ok := env.id.Dir()
	if !ok {
		t.Fatal("client id has no owner dir")
	}

	// Owner O has repo A with a live binding, and repo B with only an archived
	// binding.
	env.repoID = "repo-a"
	bareA, _ := seedServedBinding(t, env, "live-binding", store.ServeFacts{RepoID: env.repoID})

	env.repoID = "repo-b"
	bareB, _ := seedServedBinding(t, env, "archived-binding", store.ServeFacts{RepoID: env.repoID})
	rt := env.runtime(t)
	if _, err := relevo.Unbind(ctx, rt, "archived-binding", true); err != nil {
		t.Fatalf("unbind archived-binding: %v", err)
	}

	// Unrelated file repos/<O>/notes.txt and non-owner dir repos/not-an-owner/x.git.
	ownerRepoDir := filepath.Join(env.srv.cfg.Root, "repos", ownerDir)
	notesPath := filepath.Join(ownerRepoDir, "notes.txt")
	if err := os.WriteFile(notesPath, []byte("some notes"), 0644); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}
	nonOwnerDir := filepath.Join(env.srv.cfg.Root, "repos", "not-an-owner", "x.git")
	if err := os.MkdirAll(nonOwnerDir, 0755); err != nil {
		t.Fatalf("mkdir non-owner dir: %v", err)
	}

	// Another owner with an unreadable store (its record row cannot be
	// decoded): on List error pruneUnusedRepos must skip the owner and
	// preserve its repo.
	failOwnerHex := strings.Repeat("b", 64)
	trackTmpRoot(t, env.srv, filepath.Join(env.srv.cfg.Root, "bindings", failOwnerHex))
	failBareRepo := filepath.Join(env.srv.cfg.Root, "repos", failOwnerHex, "unpruned.git")
	if err := env.gitClient.InitBare(ctx, failBareRepo); err != nil {
		t.Fatalf("init bare failOwner: %v", err)
	}
	failOwner, ok := remote.IDFromDir(failOwnerHex)
	if !ok {
		t.Fatalf("failOwner hex %q has no id", failOwnerHex)
	}
	storetest.PutDoc(t, env.srv.cfg.DB, string(failOwner), "broken", "{")

	if err := env.srv.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}

	if _, err := os.Stat(bareA); err != nil {
		t.Errorf("repo A stat err = %v, want it to exist", err)
	}
	if _, err := os.Stat(bareB); !os.IsNotExist(err) {
		t.Errorf("repo B stat err = %v, want not exist", err)
	}
	if _, err := os.Stat(notesPath); err != nil {
		t.Errorf("notes.txt stat err = %v, want it to exist", err)
	}
	if _, err := os.Stat(nonOwnerDir); err != nil {
		t.Errorf("not-an-owner/x.git stat err = %v, want it to exist", err)
	}
	if _, err := os.Stat(failBareRepo); err != nil {
		t.Errorf("failOwner bare repo stat err = %v, want it preserved on List error", err)
	}
}

func TestTickPruneRemovesTheEmptyOwnerDir(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	ownerDir, ok := env.id.Dir()
	if !ok {
		t.Fatal("client id has no owner dir")
	}

	bare, _ := seedServedBinding(t, env, "only-binding", store.ServeFacts{RepoID: env.repoID})
	rt := env.runtime(t)
	if _, err := relevo.Unbind(ctx, rt, "only-binding", true); err != nil {
		t.Fatalf("unbind: %v", err)
	}

	if err := env.srv.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}

	if _, err := os.Stat(bare); !os.IsNotExist(err) {
		t.Errorf("bare repo stat err = %v, want not exist", err)
	}
	ownerRepoDir := filepath.Join(env.srv.cfg.Root, "repos", ownerDir)
	if _, err := os.Stat(ownerRepoDir); !os.IsNotExist(err) {
		t.Errorf("owner repo dir %s stat err = %v, want not exist", ownerRepoDir, err)
	}
}

func TestCreateAfterPruneRecreatesTheRepo(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	bare, _ := seedServedBinding(t, env, "first-binding", store.ServeFacts{RepoID: env.repoID})
	rt := env.runtime(t)
	if _, err := relevo.Unbind(ctx, rt, "first-binding", true); err != nil {
		t.Fatalf("unbind: %v", err)
	}

	if err := env.srv.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}

	if _, err := os.Stat(bare); !os.IsNotExist(err) {
		t.Fatalf("bare repo %s still exists after tick", bare)
	}

	createBody, err := json.Marshal(remote.CreateBindingRequest{
		Name:       "recreated",
		RepoID:     env.repoID,
		BaseCommit: env.headSHA,
	})
	if err != nil {
		t.Fatalf("marshal create body: %v", err)
	}
	req := signedRequest(t, env.kp, "POST", "/v1/bindings", createBody)
	rec := httptest.NewRecorder()
	env.srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body: %s", rec.Code, rec.Body.String())
	}

	if _, err := os.Stat(bare); err != nil {
		t.Fatalf("bare repo %s stat err = %v; want it recreated", bare, err)
	}

	b, err := rt.Store.Load("recreated")
	if err != nil {
		t.Fatalf("load binding: %v", err)
	}
	if b.Serve == nil || b.Serve.BareRepo != bare {
		t.Fatalf("binding BareRepo = %v, want %s", b.Serve, bare)
	}
}

func TestTickPruneKeepsAnOwnerDirAPendingBindPinned(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	ownerDir, ok := env.id.Dir()
	if !ok {
		t.Fatal("client id has no owner dir")
	}
	bare, _ := seedServedBinding(t, env, "archived-binding", store.ServeFacts{RepoID: env.repoID})
	if _, err := relevo.Unbind(ctx, env.runtime(t), "archived-binding", true); err != nil {
		t.Fatalf("unbind: %v", err)
	}
	ownerRepoDir := filepath.Join(env.srv.cfg.Root, "repos", ownerDir)
	unpin := pinBareRepo(filepath.Join(ownerRepoDir, "not-yet-created.git"))
	defer unpin()

	if err := env.srv.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}

	if _, err := os.Stat(bare); !os.IsNotExist(err) {
		t.Errorf("bare repo stat err = %v, want the unused repo pruned", err)
	}
	if _, err := os.Stat(ownerRepoDir); err != nil {
		t.Errorf("owner repo dir %s stat err = %v, want it kept for the pinned bind", ownerRepoDir, err)
	}
}

func TestCollectSettledDirtyWorktreeSurvivesTick(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	dirtyBare, dirtyWT := seedServedBinding(t, env, "dirty", store.ServeFacts{
		RepoID:      env.repoID,
		ClosedRound: 1,
	})
	cleanBare, cleanWT := seedServedBinding(t, env, "clean", store.ServeFacts{
		RepoID:      env.repoID,
		ClosedRound: 1,
	})

	confirmBinding(t, env, "dirty")
	cleanID := confirmBinding(t, env, "clean")

	// Written after the confirmation, this is on the server alone.
	untracked := filepath.Join(dirtyWT, "uncommitted.txt")
	if err := os.WriteFile(untracked, []byte("dirty content\n"), 0o644); err != nil {
		t.Fatalf("write untracked file: %v", err)
	}

	base := env.srv.cfg.Now
	env.srv.cfg.Now = func() time.Time { return base().Add(2 * time.Hour) }

	if err := env.srv.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}

	rt := env.runtime(t)
	bindings, err := rt.Store.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	names := map[string]bool{}
	for _, b := range bindings {
		names[b.Name] = true
	}
	if !names["dirty"] {
		t.Error("dirty settled binding was collected; want it surviving the tick")
	}
	if names["clean"] {
		t.Error("clean settled twin is still in List; want it collected")
	}

	if slices.Contains(storetest.Archived(t, rt.Store), "dirty") {
		t.Error("dirty binding was archived; want it live")
	}
	assertDirtySurvived(t, ctx, env, dirtyBare, dirtyWT, untracked)

	if _, err := os.Stat(cleanWT); !os.IsNotExist(err) {
		t.Errorf("clean worktree still present (stat err = %v); want it removed", err)
	}
	requireRefGone(t, ctx, env.gitClient, cleanBare, "refs/heads/relevo/clean")
	cleanRefs, err := env.gitClient.ListRefs(ctx, cleanBare, "refs/relevo/clean/")
	if err != nil {
		t.Fatalf("list clean refs: %v", err)
	}
	if len(cleanRefs) != 0 {
		t.Errorf("clean refs/relevo/clean/* = %v; want none", cleanRefs)
	}
	requirePurged(t, env, cleanID)
	if waiting, err := rt.Store.WaitingRounds(); err != nil || len(waiting) != 1 || waiting[0].Name != "dirty" {
		t.Errorf("WaitingRounds = %+v, %v, want the dirty binding's round to be collected again", waiting, err)
	}
}

// assertDirtySurvived pins that a skipped dirty binding kept its worktree,
// its uncommitted file, its branch and its relevo refs.
func assertDirtySurvived(t *testing.T, ctx context.Context, env *testEnv, bare, wt, untracked string) {
	t.Helper()
	if _, err := os.Stat(wt); err != nil {
		t.Errorf("dirty worktree stat = %v; want it present", err)
	}
	if got, err := os.ReadFile(untracked); err != nil || string(got) != "dirty content\n" {
		t.Errorf("untracked file = %q, %v; want it intact", got, err)
	}
	requireRefPresent(t, ctx, env.gitClient, bare, "refs/heads/relevo/dirty")
	refs, err := env.gitClient.ListRefs(ctx, bare, "refs/relevo/dirty/")
	if err != nil {
		t.Fatalf("list dirty refs: %v", err)
	}
	if len(refs) == 0 {
		t.Error("refs/relevo/dirty/* missing; want them kept")
	}
}

// TestWorkWrittenAfterTheCloseOutlivesItsWorktree leaves a done binding alone for a week
// with a file in its tree that no close recorded: the tree goes and the file stays.
func TestWorkWrittenAfterTheCloseOutlivesItsWorktree(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	rt, b := closedRound(t, env, "api")
	if err := os.WriteFile(filepath.Join(b.Worktree, "last.txt"), []byte("last\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := relevo.Done(ctx, rt, "api"); err != nil {
		t.Fatal(err)
	}
	base := env.srv.cfg.Now
	env.srv.cfg.Now = func() time.Time { return base().Add(8 * 24 * time.Hour) }
	// Nothing may ask for the manifest before this: that keeps the work too.
	if err := env.srv.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	env.srv.cfg.Now = base
	if _, err := os.Stat(b.Worktree); !os.IsNotExist(err) {
		t.Fatalf("the worktree after eight days: %v, want it gone", err)
	}
	m := askManifest(t, env, "api", 1)
	if m.DirtyCommit == "" {
		t.Fatal("the manifest names no uncommitted work")
	}
	if files := runGit(t, b.Serve.BareRepo, "ls-tree", "--name-only", m.DirtyCommit); !strings.Contains(files, "last.txt") {
		t.Errorf("the uncommitted work holds %q, want last.txt in it", files)
	}
}

// TestARewrittenBranchDoesNotReplaceTheKeptCommit moves the branch of a done binding away
// from the commit its round closed on. The commit stays, the client is told why the round
// cannot be named, and the worktree stays for whoever looks into it.
func TestARewrittenBranchDoesNotReplaceTheKeptCommit(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	rt, b := closedRound(t, env, "api")
	m := askManifest(t, env, "api", 1)
	if _, err := relevo.Done(ctx, rt, "api"); err != nil {
		t.Fatal(err)
	}
	runGit(t, b.Worktree, "commit", "--amend", "-m", "another commit in its place")

	resp, body := doSigned(t, env.ts, env.kp, "GET", "/v1/bindings/api/rounds/1/manifest", nil, "")
	if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(string(body), errWorkRewritten.Error()) {
		t.Errorf("manifest = %d %s, want a 500 that says %q", resp.StatusCode, body, errWorkRewritten)
	}
	base := env.srv.cfg.Now
	env.srv.cfg.Now = func() time.Time { return base().Add(8 * 24 * time.Hour) }
	if err := env.srv.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	env.srv.cfg.Now = base
	if _, err := os.Stat(b.Worktree); err != nil {
		t.Errorf("the worktree whose work could not be kept: %v, want it there", err)
	}
	if got := strings.TrimSpace(runGit(t, b.Serve.BareRepo, "rev-parse", remote.RoundHeadRef(m.Binding, 1))); got != m.Commits[0] {
		t.Errorf("the round's ref is at %s, want still %s", got, m.Commits[0])
	}
}

// TestSharedFileSurvivesAnotherBindingsCleanup collects one of two bindings that were
// sent the same plan and gave the same report. Each such file is stored once, and the
// other binding still names it.
func TestSharedFileSurvivesAnotherBindingsCleanup(t *testing.T) {
	env := setupTestEnv(t)
	rt, _ := closedRound(t, env, "api")
	closedRound(t, env, "web")
	if err := os.WriteFile(rt.Store.CheckLogPath("api", 1, 1), []byte("of api alone\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/done", nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	id := confirmBinding(t, env, "api")
	webID, err := rt.Store.RecordID("web")
	if err != nil {
		t.Fatal(err)
	}
	askManifest(t, env, "web", 1) // it saves what is still on the disk
	mine, err := rt.Store.SavedFiles(id)
	if err != nil {
		t.Fatal(err)
	}

	base := env.srv.cfg.Now
	env.srv.cfg.Now = func() time.Time { return base().Add(2 * time.Hour) }
	if err := env.srv.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	requirePurged(t, env, id)

	kept, err := rt.Store.SavedFiles(webID)
	if err != nil || len(kept) == 0 {
		t.Fatalf("files of web = %+v, %v", kept, err)
	}
	shared := 0
	for _, f := range kept {
		if ok, err := rt.Store.HasSaved(f.Hash); err != nil || !ok {
			t.Errorf("%s of web went with api: %v, %v", f.Name, ok, err)
		}
		if slices.ContainsFunc(mine, func(m db.RoundFile) bool { return m.Hash == f.Hash }) {
			shared++
		}
	}
	if shared == 0 {
		t.Error("the two bindings share no file, so the test pins nothing")
	}
	for _, f := range mine {
		named := slices.ContainsFunc(kept, func(k db.RoundFile) bool { return k.Hash == f.Hash })
		if ok, err := rt.Store.HasSaved(f.Hash); err != nil || ok != named {
			t.Errorf("%s of api is still saved: %v, %v, want %v", f.Name, ok, err, named)
		}
	}
}

// TestFilesOfARunningSaveAreNotCollected looks for unused files while a save has stored
// its file and not yet committed the row that names it.
func TestFilesOfARunningSaveAreNotCollected(t *testing.T) {
	env := setupTestEnv(t)
	rt, _ := closedRound(t, env, "api")
	id, err := rt.Store.RecordID("api")
	if err != nil {
		t.Fatal(err)
	}
	files, err := filestore.Open(db.FilesDir(env.srv.cfg.DB.Dir()))
	if err != nil {
		t.Fatal(err)
	}
	release, err := files.Hold()
	if err != nil {
		t.Fatal(err)
	}
	hash, size, err := files.Put(strings.NewReader("a file that no row names yet"))
	if err != nil {
		t.Fatal(err)
	}
	collected := make(chan bool, 1)
	go func() { collected <- env.srv.collectFiles() }()
	select {
	case <-collected:
		t.Error("the files were looked through during a save")
	case <-time.After(300 * time.Millisecond):
	}
	if err := env.srv.cfg.DB.Tx(func(tx *db.Tx) error {
		_, err := tx.RoundFilePut(id, db.RoundFile{Name: "001-late.log", Round: 1, Hash: hash, Bytes: size, MTime: time.Now()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	release()
	if !<-collected {
		t.Error("collectFiles failed")
	}
	if ok, err := files.Has(hash); err != nil || !ok {
		t.Errorf("the file of the save is gone: %v, %v", ok, err)
	}
}

// TestResultsThatWaitTooLongAreShown pins what `relevo serve status` says of a round that
// no machine has collected for a week: which, whose, how old and how large.
func TestResultsThatWaitTooLongAreShown(t *testing.T) {
	env := setupTestEnv(t)
	rt, b := closedRound(t, env, "api")
	m := askManifest(t, env, "api", 1)
	if err := teardownServed(context.Background(), rt, b); err != nil {
		t.Fatal(err)
	}
	if _, err := relevo.Unbind(context.Background(), rt, "api", true); err != nil {
		t.Fatal(err)
	}
	waiting := func() []WaitingResult {
		t.Helper()
		owners, builders, err := AdminStatus(context.Background(), env.srv)
		if err != nil {
			t.Fatal(err)
		}
		doc := StatusDocument(owners, builders)
		if len(doc.Owners) != 1 || doc.Owners[0].Owner != string(env.id) {
			t.Fatalf("owners = %+v, want the one client", doc.Owners)
		}
		return doc.Owners[0].Waiting
	}
	if got := waiting(); len(got) != 0 {
		t.Errorf("a round that just closed is shown: %+v", got)
	}
	base := env.srv.cfg.Now
	env.srv.cfg.Now = func() time.Time { return base().Add(9 * 24 * time.Hour) }
	var size int64
	for _, f := range m.Files {
		size += f.Bytes
	}
	got := waiting()
	if len(got) != 1 || got[0].Name != "api" || got[0].Binding != m.Binding || got[0].Round != 1 || got[0].Age != "9 days" || got[0].Bytes != size {
		t.Errorf("waiting = %+v, want round 1 of api, 9 days old with %d bytes", got, size)
	}
}
