package serve

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// ownersOf returns the client of each binding the server holds, by record id.
func ownersOf(t *testing.T, env *testEnv) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, c := range env.srv.clients.List() {
		for _, read := range []func(string) ([]db.Binding, error){env.srv.cfg.DB.LiveBindings, env.srv.cfg.DB.RemovedServed} {
			rows, err := read(string(c.ID))
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				out[row.ID] = row.Owner + "/" + row.Name
			}
		}
	}
	return out
}

func revoke(t *testing.T, env *testEnv, id remote.ClientID) {
	t.Helper()
	if err := env.srv.clients.Revoke(id, time.Now()); err != nil {
		t.Fatal(err)
	}
}

// TestReassignNeedsARevokedClient pins every pair that is refused, and that a refusal
// leaves the live list and the rounds as they are.
func TestReassignNeedsARevokedClient(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	rt, _ := closedRound(t, env, "api")
	zen, gone := addOwner(t, env, "zen"), addOwner(t, env, "gone")
	revoke(t, env, gone.id)
	before := ownersOf(t, env)

	refused := func(what, lost, other string, want error) {
		t.Helper()
		res, err := Reassign(ctx, env.srv, lost, other)
		if !errors.Is(err, want) || len(res.Bindings) != 0 {
			t.Errorf("%s: Reassign = %+v, %v, want %v", what, res, err, want)
		}
		if _, err := rt.Store.Load("api"); err != nil {
			t.Errorf("%s: the binding left the live list: %v", what, err)
		}
		if after := ownersOf(t, env); len(after) != len(before) || after[mustRecordID(t, rt.Store, "api")] != string(env.id)+"/api" {
			t.Errorf("%s: the server holds %v, had %v", what, after, before)
		}
	}
	refused("not revoked", "alice", "zen", ErrNotRevoked)
	refused("nobody", "nobody", "zen", ErrNoSuchClient)
	revoke(t, env, env.id)
	refused("to nobody", "alice", "nobody", ErrNoSuchClient)
	refused("to a revoked one", "alice", "gone", ErrClientRevoked)
	refused("to itself", "alice", "alice", ErrClientRevoked)
	dir, _ := zen.id.Dir()
	if _, err := os.Stat(filepath.Join(env.srv.cfg.Root, "bindings", dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("zen has a directory before it has anything: %v", err)
	}

	res, err := Reassign(ctx, env.srv, "alice", "zen")
	if err != nil || res.Rounds != 1 || !slices.Equal(res.Bindings, []string{"api"}) {
		t.Fatalf("Reassign = %+v, %v", res, err)
	}
	// The clean-up walks these, and nothing else makes one for a client that never bound.
	if _, err := os.Stat(filepath.Join(env.srv.cfg.Root, "bindings", dir)); err != nil {
		t.Errorf("the clean-up does not come by what zen got: %v", err)
	}
	if again, err := Reassign(ctx, env.srv, "alice", "zen"); err != nil || len(again.Bindings) != 0 {
		t.Errorf("a second Reassign = %+v, %v, want nothing left to give", again, err)
	}
	if waiting := unconfirmed(t, env, zen.kp); len(waiting) != 1 || waiting[0].HandedOver == nil || waiting[0].HandedOver.RepoID != env.repoID {
		t.Errorf("zen is told of %+v", waiting)
	}
}

func mustRecordID(t *testing.T, st *store.Store, name string) string {
	t.Helper()
	id, err := st.RecordID(name)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestReassignRefusesWhatStillRuns has a round in the queue, runs it, then only a check of
// the closed round, and then a chain between two rounds. The binding beside it, which could
// move, stays too, and the refusal names what helps on a server.
func TestReassignRefusesWhatStillRuns(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t, func(cfg *Config) { cfg.MaxBuilders = 1 })
	rt, _ := closedRound(t, env, "api")
	zen := addOwner(t, env, "zen")
	resp, body := sendRound(t, env, zen.kp, zen.clientDir, zen.repoID, zen.headSHA, "busy", "# Plan of zen")
	requireCreated(t, resp, body, "the round that holds the only place")
	form, ct := makeRoundForm(t, 1, "# Plan 1", createAndAbsorb(t, env, "web"))
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/web/rounds", form, ct)
	requireStatus(t, resp, body, http.StatusCreated)
	revoke(t, env, env.id)

	still := func(what, says string) {
		t.Helper()
		_, err := Reassign(ctx, env.srv, "alice", "zen")
		for _, name := range []string{"api", "web"} {
			if _, err := rt.Store.Load(name); err != nil {
				t.Errorf("%s: %s left the live list: %v", what, name, err)
			}
		}
		if !errors.Is(err, ErrStillRunning) || !strings.Contains(err.Error(), says) {
			t.Fatalf("%s: Reassign = %v, want %v with %q", what, err, ErrStillRunning, says)
		}
		// unbind refuses a chain's member, and stop takes no client.
		if strings.Contains(err.Error(), "relevo stop") || strings.Contains(err.Error(), "unbind") != (what != "a chain") {
			t.Errorf("%s: it names a command that does not help: %v", what, err)
		}
	}
	still("a queued round", "round 1 of web is queued; wait for it")
	other := testRuntime(t, env.srv, zen.id)
	finishRound(t, env, other, "busy", 1)
	still("a round", "round 1 of web is running; wait for it")
	finishRound(t, env, rt, "web", 1)
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		b, err := tx.Load("web")
		if err != nil {
			return err
		}
		b.CheckRun = &store.CheckRun{ID: "c1"}
		r, err := tx.RunnerStarting(store.RunnerStart{Part: store.PartCheck, Token: "a-token", At: time.Now(), Binding: &b})
		if err != nil {
			return err
		}
		return tx.RunnerRunning(r, 1<<30, 1)
	}); err != nil {
		t.Fatal(err)
	}
	still("a check", "the check of web runs; wait for it")

	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		b, err := tx.Load("web")
		if err != nil {
			return err
		}
		b.CheckRun = nil
		if err := tx.Save(b); err != nil {
			return err
		}
		return tx.ChainPut(db.ChainRow{
			ID: "ch-1", Name: "shop", Owner: string(env.id), Status: "running", Phase: "build", Step: "building",
			Plan: 1, Plans: 1, Builder: "web", CreatedAt: time.Now(), UpdatedAt: time.Now(),
		})
	}); err != nil {
		t.Fatal(err)
	}
	still("a chain", "web belongs to a running chain; wait until the chain ends")
}

// TestReassignMovesABindingWhole has one with a round that the lost client confirmed and one
// that it did not. The other client is told of the second alone, can read both, and is the
// only one to be waited for.
func TestReassignMovesABindingWhole(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	rt, _ := closedRound(t, env, "api")
	id := mustRecordID(t, rt.Store, "api")
	form, ct := makeRoundForm(t, 2, "# Plan 2", nil)
	resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/rounds", form, ct)
	requireStatus(t, resp, body, http.StatusCreated)
	finishRound(t, env, rt, "api", 2)
	settleStreams(t, rt, "api")
	first := askManifest(t, env, "api", 1)
	if status, code := postConfirm(t, env, "api", 1, confirmationOf(first.Hash())); status != http.StatusOK {
		t.Fatalf("alice confirms round 1: %d %s", status, code)
	}
	zen := addOwner(t, env, "zen")
	revoke(t, env, env.id)

	if res, err := Reassign(ctx, env.srv, "alice", "zen"); err != nil || res.Rounds != 1 || !slices.Equal(res.Bindings, []string{"api"}) {
		t.Fatalf("Reassign = %+v, %v, want one round to collect", res, err)
	}
	heir := *env
	heir.kp, heir.id = zen.kp, zen.id
	if waiting := unconfirmed(t, env, zen.kp); len(waiting) != 1 || waiting[0].Binding != id || waiting[0].Round != 2 {
		t.Errorf("zen is told of %+v, want round 2 alone", waiting)
	}
	if got := askManifest(t, &heir, id, 1); got.Hash() != first.Hash() || len(got.Files) == 0 {
		t.Errorf("zen reads round 1 as %+v, and alice read %+v", got, first)
	}
	tickLater := func() {
		t.Helper()
		env.srv.cfg.Now = func() time.Time { return time.Now().Add(2 * ackedGrace) }
		defer func() { env.srv.cfg.Now = time.Now }()
		if err := env.srv.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	tickLater()
	if owners := ownersOf(t, env); owners[id] != string(zen.id)+"/api" {
		t.Errorf("the server holds %v before zen has round 2", owners)
	}
	if status, code := postConfirm(t, &heir, id, 2, confirmationOf(askManifest(t, &heir, id, 2).Hash())); status != http.StatusOK {
		t.Fatalf("zen confirms round 2: %d %s", status, code)
	}
	tickLater()
	requirePurged(t, env, id)
}

// TestReassignMovesOnlyWhatNobodyHas confirms one of two bindings: the lost client keeps
// it, and the other client reaches nothing of it.
func TestReassignMovesOnlyWhatNobodyHas(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	rt, _ := closedRound(t, env, "api")
	closedRound(t, env, "web")
	confirmed := confirmBinding(t, env, "web")
	open := mustRecordID(t, rt.Store, "api")
	zen := addOwner(t, env, "zen")
	revoke(t, env, env.id)

	if _, err := Reassign(ctx, env.srv, "alice", "zen"); err != nil {
		t.Fatal(err)
	}
	owners := ownersOf(t, env)
	if owners[open] != string(zen.id)+"/api" || owners[confirmed] != string(env.id)+"/web" {
		t.Errorf("the server holds %v", owners)
	}
	for id, want := range map[string]int{open: http.StatusOK, confirmed: http.StatusNotFound} {
		if resp, _ := doSigned(t, env.ts, zen.kp, "GET", "/v1/bindings/"+id+"/rounds/1/manifest", nil, ""); resp.StatusCode != want {
			t.Errorf("zen asks for %s = %d, want %d", owners[id], resp.StatusCode, want)
		}
	}
}
