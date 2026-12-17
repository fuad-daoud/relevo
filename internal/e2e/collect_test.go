package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/serve"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/trail"
)

// fakeClock is the one clock of the server and of the machine that signs for it.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// settingsRemote remembers what a round was sent with.
type settingsRemote struct {
	relevo.RemoteClient
	settings []byte
}

func (r *settingsRemote) StartRound(ctx context.Context, server, name string, round int, plan, settings []byte, bundle io.Reader, tier, candidate string, force bool, tags []remote.TagRef, retryOnUnreachable bool, verify *bool) (remote.BindingView, error) {
	r.settings = settings
	return r.RemoteClient.StartRound(ctx, server, name, round, plan, settings, bundle, tier, candidate, force, tags, retryOnUnreachable, verify)
}

// plant writes size bytes of lines to path, each line another.
func plant(t *testing.T, path string, size int, line string) {
	t.Helper()
	var body bytes.Buffer
	for i := 0; body.Len() < size; i++ {
		fmt.Fprintf(&body, line+"\n", i)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestNothingIsDeletedBeforeAllFilesAreConfirmed closes three rounds while the machine
// that sent them is away: one with a 20 MB diff, one with a 60 MB stream and one with
// artifacts over the limit, and a check log that is written after the last close. The
// server keeps all of it for a month and gives up only the worktree. Then the machine
// comes back, takes the three reports and every file and commit, and only after that the
// server is empty.
func TestNothingIsDeletedBeforeAllFilesAreConfirmed(t *testing.T) {
	ctx := context.Background()
	quietServerMaintenance(t)
	clock := &fakeClock{now: time.Now()}
	wide := git.NewClient("git", 2*time.Minute, 64<<20)
	var root, files string
	sctx, cancel := context.WithCancel(ctx)
	srv, url, fp, enroll, srvStore, runner := newServerWithContext(t, sctx, cancel, policy.Policy{}, func(cfg *serve.Config) {
		cfg.Now, cfg.Git = clock.Now, wide
		root, files = cfg.Root, db.FilesDir(cfg.DB.Dir())
		// The test alone says when the server looks around.
		cfg.Interval = time.Hour
	})
	rt, kp := newClient(t, url, fp)
	rt.Now, rt.Git = clock.Now, wide
	rt.Transport = remote.NewBundleTransport(wide, t.TempDir())
	asks := &settingsRemote{RemoteClient: client.New(remote.Servers{"zen": {URL: url, Fingerprint: fp}}, kp, clock.Now)}
	rt.Remote = asks
	owner := enroll(keys.MarshalPublic(kp.Public, "test client"))
	repo := newRepo(t)
	if _, err := relevo.Add(ctx, rt, relevo.AddOptions{Name: "api", Server: "zen", Repo: repo}); err != nil {
		t.Fatalf("relevo.Add: %v", err)
	}
	planFile := filepath.Join(t.TempDir(), "plan.md")
	if err := os.WriteFile(planFile, []byte("# Plan for api\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := relevo.Send(ctx, rt, "api", planFile, relevo.SendOptions{}); err != nil {
		t.Fatalf("relevo.Send: %v", err)
	}

	st := srvStore(owner)
	serverRT := relevo.Runtime{DiskFree: plentyDisk, Store: st, Git: wide, Runner: runner}
	sb, err := st.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	tick := func() {
		t.Helper()
		if err := srv.Tick(ctx); err != nil {
			t.Fatalf("srv.Tick: %v", err)
		}
	}
	closeRound := func(round int, more func()) {
		t.Helper()
		if round > 1 {
			// The round after it is sent by this machine's key, but nothing here hears of it.
			if _, err := asks.StartRound(ctx, "zen", "api", round, []byte("# Plan\n"), asks.settings, nil, "", "", false, nil, false, nil); err != nil {
				t.Fatalf("start round %d: %v", round, err)
			}
		}
		more()
		finishRound(t, serverRT, "api", round, fmt.Sprintf("round %d", round))
		tick()
		clock.advance(time.Minute)
	}
	closeRound(1, func() {
		plant(t, filepath.Join(sb.Worktree, "big.txt"), 20<<20, "line %d of a file that makes the diff large")
		runGit(t, sb.Worktree, "add", "big.txt")
		runGit(t, sb.Worktree, "commit", "-m", "big")
	})
	closeRound(2, func() {
		plant(t, st.StreamPath("api", 2), 60<<20, `{"type":"system","n":%d,"pad":"`+strings.Repeat("x", 4000)+`"}`)
		f, err := os.OpenFile(st.StreamPath("api", 2), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, werr := f.WriteString("\n" + trail.ExitTrailer + "0\n")
		if err := f.Close(); err != nil || werr != nil {
			t.Fatal(err, werr)
		}
	})
	closeRound(3, func() {
		plant(t, filepath.Join(st.ArtifactDir("api", 3, "builder"), "shots", "all.bin"), 30<<20, "artifact %d")
		if err := os.WriteFile(filepath.Join(sb.Worktree, "unfinished.txt"), []byte("not committed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	// `relevo done` reached the server, and then the machine went away.
	if _, err := asks.Done(ctx, "zen", "api"); err != nil {
		t.Fatalf("Done: %v", err)
	}
	plant(t, st.CheckLogPath("api", 3, 1), 100, "late check output %d")

	for day := range 30 {
		tick()
		_, err := os.Stat(sb.Worktree)
		if gone := os.IsNotExist(err); gone != (day >= 7) {
			t.Fatalf("day %d: the worktree is gone: %v", day, gone)
		}
		clock.advance(24 * time.Hour)
	}

	waiting, err := asks.Unconfirmed(ctx, "zen")
	if err != nil || len(waiting) != 3 {
		t.Fatalf("after a month the server waits for %+v, %v, want 3 rounds", waiting, err)
	}
	var manifests []remote.Manifest
	sizes := map[string]int64{}
	for i, w := range waiting {
		if w.Round != i+1 {
			t.Errorf("round %d comes as number %d, want the oldest first", w.Round, i+1)
		}
		m, err := asks.RoundManifest(ctx, "zen", w.Binding, w.Round)
		if err != nil {
			t.Fatalf("manifest of round %d: %v", w.Round, err)
		}
		manifests = append(manifests, m)
		for _, f := range m.Files {
			sizes[f.Name] = f.Bytes
		}
		if len(m.Commits) == 0 {
			t.Errorf("round %d names no commits", w.Round)
		}
	}
	for name, least := range map[string]int64{
		"001-diff.patch": 20 << 20, "002-runner.jsonl": 60 << 20, "003-builder/shots/all.bin": 30 << 20,
		filepath.Base(st.CheckLogPath("api", 3, 1)): 100, "001-report.md": 1, "003-report.md": 1,
	} {
		if sizes[name] < least {
			t.Errorf("%s has %d bytes in the manifests, want at least %d; they name %v", name, sizes[name], least, sizes)
		}
	}
	if manifests[2].DirtyCommit == "" {
		t.Error("the work that round 3 left uncommitted is not named")
	}

	// The machine is back: first every report, the oldest first, then the rest.
	daemon := relevo.NewDaemon(rt, time.Second)
	tickUntil(t, time.Minute, func() bool {
		_ = daemon.Tick(ctx)
		b, err := rt.Store.Load("api")
		return err == nil && b.Round == 4
	})
	entries, err := rt.Store.ReadLog("api")
	if err != nil {
		t.Fatal(err)
	}
	var reports []int
	for _, e := range entries {
		if e.Kind == store.KindReport {
			reports = append(reports, e.Round)
			if want := fmt.Sprintf("finished round %d on zen", e.Round); !strings.Contains(e.Payload, want) {
				t.Errorf("the report entry of round %d says %q, want %q in it", e.Round, e.Payload, want)
			}
		}
	}
	if !slices.Equal(reports, []int{1, 2, 3}) {
		t.Errorf("reports came for rounds %v, want 1, 2 and 3", reports)
	}
	// Each is that round's own, before anything else of the rounds is collected.
	for round, changed := range map[int]string{1: "big.txt", 2: "", 3: "unfinished.txt"} {
		body, err := rt.Store.ReadFile(rt.Store.ReportPath("api", round))
		if want := fmt.Sprintf("# Round %d Report", round); err != nil || !strings.Contains(string(body), want) {
			t.Errorf("the report of round %d = %q, %v, want %q in it", round, body, err, want)
		}
		diff, err := rt.Store.ReadFile(rt.Store.DiffPath("api", round))
		if err != nil || !strings.Contains(string(diff), changed) {
			t.Errorf("the diff of round %d has %d bytes, %v, want %q in it", round, len(diff), err, changed)
		}
		if round != 1 && strings.Contains(string(diff), "big.txt") {
			t.Errorf("the diff of round %d is the one of round 1", round)
		}
	}
	tick()
	if left, err := asks.Unconfirmed(ctx, "zen"); err != nil || len(left) != 3 {
		t.Fatalf("with the reports alone the server waits for %+v, %v, want still 3 rounds", left, err)
	}
	collectAll(t, rt, 3)
	requireHeld(t, rt, repo, manifests)

	kept := map[string]string{
		"saved files": files, "repositories": filepath.Join(root, "repos"),
	}
	for what, dir := range kept {
		if len(filesUnder(t, dir)) == 0 {
			t.Errorf("no %s under %s before the cleanup, so the test looks in the wrong place", what, dir)
		}
	}
	tick()
	if _, err := st.Load("api"); err != nil {
		t.Errorf("the server's binding right after the confirmation: %v", err)
	}
	clock.advance(2 * time.Hour)
	tick()
	if bindings, err := st.List(); err != nil || len(bindings) != 0 {
		t.Errorf("the server's bindings = %+v, %v, want none", bindings, err)
	}
	if removed, err := st.RemovedServed(); err != nil || len(removed) != 0 {
		t.Errorf("removed bindings still kept = %d, %v, want none", len(removed), err)
	}
	for what, dir := range kept {
		if left := filesUnder(t, dir); len(left) != 0 {
			t.Errorf("%s left on the server: %q", what, left)
		}
	}
	// What the machine has did not depend on the server.
	requireHeld(t, rt, repo, manifests)
}

// requireHeld checks that every file and commit of the manifests is on this machine.
func requireHeld(t *testing.T, rt relevo.Runtime, repo string, manifests []remote.Manifest) {
	t.Helper()
	id, err := rt.Store.RecordID("api")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := rt.Store.SavedFiles(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range manifests {
		for _, f := range m.Files {
			if ok, err := rt.Store.HasSaved(f.Hash); err != nil || !ok {
				t.Errorf("%s is not saved here: %v, %v", f.Name, ok, err)
			}
			if !slices.ContainsFunc(rows, func(r db.RoundFile) bool { return r.Round == m.Round && r.Hash == f.Hash }) {
				t.Errorf("no row of round %d names %s", m.Round, f.Name)
			}
		}
		for _, sha := range append(slices.Clone(m.Commits), m.DirtyCommit) {
			if sha != "" {
				runGit(t, repo, "rev-list", "--objects", "--quiet", sha)
			}
		}
	}
}

func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err == nil && !d.IsDir() && d.Name() != filestore.LockName {
			out = append(out, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
