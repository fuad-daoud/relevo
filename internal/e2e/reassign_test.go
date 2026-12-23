package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/serve"
	"github.com/fuad-daoud/relevo/internal/store"
)

// TestReassignedRoundsAreCollected loses a machine before it collected its two rounds, and
// gives them to another one, which has a binding of the same name there and here, and here
// alone one of the name that the server gives them. The other machine gets every file and
// commit, the uncommitted work included, as a binding of its own beside those, and shows
// them as any other. Only then does the server forget the
// rounds, and the lost machine's repository with them.
func TestReassignedRoundsAreCollected(t *testing.T) {
	ctx := context.Background()
	clock := &fakeClock{now: time.Now()}
	var root string
	var machine *db.DB
	sctx, cancel := context.WithCancel(ctx)
	srv, url, fp, enroll, srvStore, runner := newServerWithContext(t, sctx, cancel, policy.Policy{}, func(cfg *serve.Config) {
		cfg.Now, cfg.Interval = clock.Now, time.Hour
		root, machine = cfg.Root, cfg.DB
	})
	tick := func() {
		t.Helper()
		if err := srv.Tick(ctx); err != nil {
			t.Fatalf("srv.Tick: %v", err)
		}
	}
	repo := newRepo(t)
	laptop, laptopKey := newClient(t, url, fp)
	lost := enroll(keys.MarshalPublic(laptopKey.Public, "laptop"))
	if _, err := relevo.Add(ctx, laptop, relevo.AddOptions{Name: "api", Server: "zen", Repo: repo, Feature: "billing"}); err != nil {
		t.Fatal(err)
	}
	st := srvStore(lost)
	onServer := relevo.Runtime{DiskFree: plentyDisk, Store: st, Git: git.NewClient("git", 10*time.Second, 0), Runner: runner}
	plan := filepath.Join(t.TempDir(), "plan.md")
	for round := 1; round <= 2; round++ {
		if err := os.WriteFile(plan, fmt.Appendf(nil, "# Plan %d\n", round), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := relevo.Send(ctx, laptop, "api", plan, relevo.SendOptions{}); err != nil {
			t.Fatal(err)
		}
		finishRound(t, onServer, "api", round, fmt.Sprintf("round %d done", round))
		if round == 2 {
			served, err := st.Load("api")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(served.Worktree, "unfinished.txt"), []byte("half\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		tick()
		if _, err := relevo.SyncRemote(ctx, laptop); err != nil {
			t.Fatal(err)
		}
	}

	clone := t.TempDir()
	runGit(t, clone, "clone", repo, ".")
	runGit(t, clone, "config", "user.name", "Test")
	runGit(t, clone, "config", "user.email", "test@example.com")
	other, otherKey := newClient(t, url, fp)
	other.Now = clock.Now
	heir := enroll(keys.MarshalPublic(otherKey.Public, "zen"))
	if _, err := relevo.Add(ctx, other, relevo.AddOptions{Name: "api", Server: "zen", Repo: clone}); err != nil {
		t.Fatal(err)
	}

	clients, err := serve.LoadClients(machine)
	if err != nil {
		t.Fatal(err)
	}
	if err := clients.Revoke(lost, clock.Now()); err != nil {
		t.Fatal(err)
	}
	res, err := serve.Reassign(ctx, srv, string(lost), string(heir))
	if err != nil || res.Rounds != 2 || !slices.Equal(res.Bindings, []string{"api-testclient"}) {
		t.Fatalf("Reassign = %+v, %v", res, err)
	}
	tick()

	var refused *client.HTTPError
	if _, err := laptop.Remote.Unconfirmed(ctx, "zen"); !errors.As(err, &refused) {
		t.Errorf("the revoked machine is answered: %v", err)
	}
	waiting, err := other.Remote.Unconfirmed(ctx, "zen")
	if err != nil || len(waiting) != 2 {
		t.Fatalf("the other machine is told of %+v, %v", waiting, err)
	}
	clock.advance(time.Minute)
	m, err := other.Remote.RoundManifest(ctx, "zen", waiting[0].Binding, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Commits) != 1 || m.DirtyCommit == "" || len(m.Files) == 0 {
		t.Fatalf("the round lost something on the way: %+v", m)
	}
	first, err := other.Remote.RoundManifest(ctx, "zen", waiting[0].Binding, 1)
	if err != nil || len(first.Commits) != 1 || len(first.Files) == 0 {
		t.Fatalf("the first round lost something on the way: %+v, %v", first, err)
	}
	if err := other.Store.Save(store.Binding{
		Name: "api-testclient", CWD: t.TempDir(), Round: 1, State: store.StateActive, Builder: store.Endpoint{Mode: store.ModeHeadless},
	}); err != nil {
		t.Fatal(err)
	}
	collectAll(t, other, 2)

	held, ok, err := other.Store.Removed("api-testclient-zen")
	if err != nil || !ok || held.RecordID != m.Binding || held.Binding.Repo != clone || held.Binding.Feature != "billing" ||
		held.Binding.Builder.Server != "zen" || held.Binding.Owner != "" {
		t.Fatalf("the other machine's own binding = %+v, %v, %v", held, ok, err)
	}
	files, err := other.Store.SavedFiles(held.RecordID)
	if err != nil {
		t.Fatal(err)
	}
	for _, round := range []remote.Manifest{first, m} {
		for _, f := range round.Files {
			saved, err := other.Store.HasSaved(f.Hash)
			if err != nil || !saved || !slices.ContainsFunc(files, func(r db.RoundFile) bool { return r.Round == round.Round && r.Hash == f.Hash }) {
				t.Errorf("%s did not arrive: %v, %v", f.Name, saved, err)
			}
		}
	}
	for asked, round := range []int{2, 1, 2} { // 0 asks for the newest one
		for section, want := range map[relevo.ShowSection]string{
			relevo.ShowPrompt: fmt.Sprintf("# Plan %d", round), relevo.ShowReport: fmt.Sprintf("# Round %d Report", round),
		} {
			got, err := relevo.Show(ctx, other, relevo.ShowOptions{Name: "api-testclient-zen", Round: asked, Section: section})
			if err != nil || got.Round != round || got.Rounds != 2 || !strings.Contains(got.Text, want) {
				t.Errorf("show --%s --round %d = %+v, %v, want round %d", section, asked, got, err, round)
			}
		}
	}
	for _, sha := range []string{first.Commits[0], m.Commits[0], m.DirtyCommit} {
		runGit(t, clone, "rev-list", "--objects", "--quiet", sha)
	}
	for _, name := range []string{"api", "api-testclient"} {
		if b, err := other.Store.Load(name); err != nil || b.State != store.StateActive || b.Round != 1 {
			t.Errorf("the binding %s = %+v, %v, want it untouched", name, b, err)
		}
	}

	clock.advance(2 * time.Hour)
	tick()
	for _, id := range []string{string(lost), string(heir)} {
		if left, err := machine.RemovedServed(id); err != nil || len(left) != 0 {
			t.Errorf("the server still holds %+v of %s, %v", left, id, err)
		}
	}
	dir, _ := lost.Dir()
	if _, err := os.Stat(filepath.Join(root, "repos", dir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the lost machine's repository is still there: %v", err)
	}
}
