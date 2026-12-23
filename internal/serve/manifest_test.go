package serve

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/view"
)

// askManifest reads one round's manifest as the env's client does.
func askManifest(t *testing.T, env *testEnv, binding string, round int) remote.Manifest {
	t.Helper()
	resp, body := doSigned(t, env.ts, env.kp, "GET", fmt.Sprintf("/v1/bindings/%s/rounds/%d/manifest", binding, round), nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	var m remote.Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("manifest: %v; body: %s", err, body)
	}
	return m
}

// postConfirm confirms a round and returns the status and the refusal's code.
func postConfirm(t *testing.T, env *testEnv, binding string, round int, req remote.ConfirmRequest) (int, remote.Code) {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	resp, body := doSigned(t, env.ts, env.kp, "POST", fmt.Sprintf("/v1/bindings/%s/rounds/%d/ack", binding, round), raw, "application/json")
	var refused remote.ErrorBody
	_ = json.Unmarshal(body, &refused)
	return resp.StatusCode, refused.Code
}

// settleStreams makes the streams of the env's runner, which has no supervisor to write
// their end, old enough to count as ended.
func settleStreams(t *testing.T, rt relevo.Runtime, name string) {
	t.Helper()
	b, err := rt.Store.Load(name)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-24 * time.Hour)
	for round := 1; round <= b.Round; round++ {
		err := os.Chtimes(rt.Store.StreamPath(name, round), old, old)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

// confirmBinding confirms every round the server holds of the binding, as a machine
// does that has collected them all, and returns its record id.
func confirmBinding(t *testing.T, env *testEnv, name string) string {
	t.Helper()
	rt := env.runtime(t)
	recordID, err := rt.Store.RecordID(name)
	if err != nil {
		t.Fatal(err)
	}
	rounds, err := rt.Store.ServedRounds(recordID)
	if err != nil {
		t.Fatal(err)
	}
	settleStreams(t, rt, name)
	for _, r := range rounds {
		req := remote.ConfirmRequest{Manifest: askManifest(t, env, name, r.Number).Hash(), HeldBy: []string{"laptop"}, Machines: 1}
		if status, code := postConfirm(t, env, name, r.Number, req); status != http.StatusOK {
			t.Fatalf("confirm round %d of %s = %d %s", r.Number, name, status, code)
		}
	}
	return recordID
}

// closedRound runs round 1 of a binding of the env's client to its close: one commit, and
// a file left uncommitted beside it. Its stream has ended.
func closedRound(t *testing.T, env *testEnv, name string) (relevo.Runtime, store.Binding) {
	t.Helper()
	form, ct := makeRoundForm(t, 1, "# Plan 1", createAndAbsorb(t, env, name))
	resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/"+name+"/rounds", form, ct)
	requireStatus(t, resp, body, http.StatusCreated)
	rt := env.runtime(t)
	b, err := rt.Store.Load(name)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"result.txt", "unfinished.txt"} {
		if err := os.WriteFile(filepath.Join(b.Worktree, file), []byte(file+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, b.Worktree, "add", "result.txt")
	runGit(t, b.Worktree, "commit", "-m", "round 1 result")
	finishRound(t, env, rt, name, 1)
	settleStreams(t, rt, name)
	if b, err = rt.Store.Load(name); err != nil {
		t.Fatal(err)
	}
	return rt, b
}

func confirmationOf(hash string) remote.ConfirmRequest {
	return remote.ConfirmRequest{Manifest: hash, HeldBy: []string{"laptop"}, Machines: 1}
}

func unconfirmed(t *testing.T, env *testEnv, kp keys.Keypair) []remote.UnconfirmedRound {
	t.Helper()
	resp, body := doSigned(t, env.ts, kp, "GET", "/v1/unconfirmed", nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	var out remote.UnconfirmedRounds
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out.Rounds
}

// TestConfirmWithAnOldManifestIsRefused confirms a round, or tries to, after each thing
// that can still be added to it: a file, uncommitted work, a log entry. What was
// collected before is not all of the round then, and the server goes on waiting.
func TestConfirmWithAnOldManifestIsRefused(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, env *testEnv, rt relevo.Runtime, b store.Binding){
		"a late check log": func(t *testing.T, _ *testEnv, rt relevo.Runtime, _ store.Binding) {
			if err := os.WriteFile(rt.Store.CheckLogPath("api", 1, 1), []byte("late\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"uncommitted work": func(t *testing.T, env *testEnv, _ relevo.Runtime, b store.Binding) {
			if err := os.WriteFile(filepath.Join(b.Worktree, "later.txt"), []byte("later\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/done", nil, "")
			requireStatus(t, resp, body, http.StatusOK)
		},
		"a log entry": func(t *testing.T, _ *testEnv, rt relevo.Runtime, _ store.Binding) {
			if err := rt.Store.AppendLog("api", store.LogEntry{
				TS: time.Now(), Round: 1, Direction: store.DirToMasterMind, Kind: store.KindSwitch, Note: "late",
			}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupTestEnv(t)
			rt, b := closedRound(t, env, "api")
			old := askManifest(t, env, "api", 1)
			change(t, env, rt, b)

			if status, code := postConfirm(t, env, "api", 1, confirmationOf(old.Hash())); status != http.StatusConflict || code != remote.CodeManifestChanged {
				t.Errorf("confirming the old manifest = %d %s, want 409 %s", status, code, remote.CodeManifestChanged)
			}
			if got := unconfirmed(t, env, env.kp); len(got) != 1 || got[0].Round != 1 {
				t.Errorf("the server waits for %+v, want round 1", got)
			}
			now := askManifest(t, env, "api", 1)
			if status, code := postConfirm(t, env, "api", 1, confirmationOf(now.Hash())); status != http.StatusOK {
				t.Fatalf("confirming the new manifest = %d %s, want 200", status, code)
			}
			if got := unconfirmed(t, env, env.kp); len(got) != 0 {
				t.Errorf("the server still waits for %+v", got)
			}
		})
	}
}

// TestWhatIsAddedAfterTheConfirmationIsCollectedToo pins the cleanup's own check: what
// came after the confirmation, by a way that told nobody, is not deleted with the rest.
func TestWhatIsAddedAfterTheConfirmationIsCollectedToo(t *testing.T) {
	for name, add := range map[string]func(rt relevo.Runtime, b store.Binding) string{
		"a check log":      func(rt relevo.Runtime, _ store.Binding) string { return rt.Store.CheckLogPath("api", 1, 1) },
		"uncommitted work": func(_ relevo.Runtime, b store.Binding) string { return filepath.Join(b.Worktree, "later.txt") },
	} {
		t.Run(name, func(t *testing.T) {
			env := setupTestEnv(t)
			rt, b := closedRound(t, env, "api")
			resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/done", nil, "")
			requireStatus(t, resp, body, http.StatusOK)
			id := confirmBinding(t, env, "api")
			if err := os.WriteFile(add(rt, b), []byte("late\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			base := env.srv.cfg.Now
			tickAfter := func(d time.Duration) {
				t.Helper()
				env.srv.cfg.Now = func() time.Time { return base().Add(d) }
				// The requests in between are signed with the real time.
				defer func() { env.srv.cfg.Now = base }()
				if err := env.srv.Tick(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			tickAfter(2 * time.Hour)
			if _, err := rt.Store.Load("api"); err != nil {
				t.Fatalf("the binding went with something nobody has: %v", err)
			}
			if got := unconfirmed(t, env, env.kp); len(got) != 1 || got[0].Binding != id {
				t.Fatalf("the server waits for %+v, want the round again", got)
			}
			confirmBinding(t, env, "api")
			tickAfter(4 * time.Hour)
			if _, err := rt.Store.Load("api"); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("Load after all of it was confirmed = %v, want ErrNotFound", err)
			}
			requirePurged(t, env, id)
		})
	}
}

// TestAConfirmationHasToSayAllOfIt pins the requests that confirm nothing.
func TestAConfirmationHasToSayAllOfIt(t *testing.T) {
	env := setupTestEnv(t)
	closedRound(t, env, "api")
	hash := askManifest(t, env, "api", 1).Hash()
	for name, req := range map[string]remote.ConfirmRequest{
		"no manifest":    {HeldBy: []string{"laptop"}, Machines: 1},
		"nobody":         {Manifest: hash, Machines: 1},
		"a blank holder": {Manifest: hash, HeldBy: []string{" "}, Machines: 1},
		"one twice":      {Manifest: hash, HeldBy: []string{"a", "a"}, Machines: 2},
		"no machines":    {Manifest: hash, HeldBy: []string{"laptop"}},
	} {
		if status, code := postConfirm(t, env, "api", 1, req); status != http.StatusBadRequest || code != remote.CodeInvalid {
			t.Errorf("%s = %d %s, want 400 %s", name, status, code, remote.CodeInvalid)
		}
	}
	resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/rounds/1/ack", []byte("{"), "application/json")
	requireStatus(t, resp, body, http.StatusBadRequest)
	if status, _ := postConfirm(t, env, "api", 1, confirmationOf("another")); status != http.StatusConflict {
		t.Errorf("a hash of nothing = %d, want 409", status)
	}
	if status, _ := postConfirm(t, env, "api", 2, confirmationOf(hash)); status != http.StatusNotFound {
		t.Errorf("a round that is not closed = %d, want 404", status)
	}
	// One of two machines holds it, and the server waits for the other.
	if status, code := postConfirm(t, env, "api", 1, remote.ConfirmRequest{Manifest: hash, HeldBy: []string{"laptop"}, Machines: 2}); status != http.StatusOK {
		t.Errorf("one of two machines = %d %s, want 200", status, code)
	}
	if got := unconfirmed(t, env, env.kp); len(got) != 1 {
		t.Errorf("the server waits for %+v, want round 1 still", got)
	}
}

// TestAnotherClientReachesNothingOfARound asks for everything of a round with another
// client's key, by the binding's name and by its record id, also for a file whose hash it
// knows because it has the same one.
func TestAnotherClientReachesNothingOfARound(t *testing.T) {
	env := setupTestEnv(t)
	closedRound(t, env, "api")
	bob := addOwner(t, env, "bob").kp
	m := askManifest(t, env, "api", 1)
	raw, err := json.Marshal(confirmationOf(m.Hash()))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"api", m.Binding} {
		base := "/v1/bindings/" + name + "/rounds/1/"
		for _, path := range []string{"manifest", "content/" + m.Files[0].Hash, "bundle"} {
			if resp, body := doSigned(t, env.ts, bob, "GET", base+path, nil, ""); resp.StatusCode != http.StatusNotFound {
				t.Errorf("GET %s%s by another client = %d %s, want 404", base, path, resp.StatusCode, body)
			}
		}
		if resp, body := doSigned(t, env.ts, bob, "POST", base+"ack", raw, "application/json"); resp.StatusCode != http.StatusNotFound {
			t.Errorf("a confirmation of %s by another client = %d %s, want 404", name, resp.StatusCode, body)
		}
	}
	if got := unconfirmed(t, env, bob); len(got) != 0 {
		t.Errorf("another client is told of %+v", got)
	}
	if got := unconfirmed(t, env, env.kp); len(got) != 1 {
		t.Errorf("the server waits for %+v, want round 1 still", got)
	}
	// Two clients may have a binding of one name.
	resp, body := doSigned(t, env.ts, env.kp, "GET", "/v1/bindings/"+m.Binding+"/rounds/x/manifest", nil, "")
	requireStatus(t, resp, body, http.StatusNotFound)
}

// TestRoundContentServesOnlyTheRoundsFiles pins the file route: from any offset, only
// what this round names, and a file the server cannot read is an error and no miss.
func TestRoundContentServesOnlyTheRoundsFiles(t *testing.T) {
	env := setupTestEnv(t)
	rt, _ := closedRound(t, env, "api")
	closedRound(t, env, "web")
	if err := os.WriteFile(rt.Store.CheckLogPath("web", 1, 1), []byte("of web alone\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, web := askManifest(t, env, "api", 1), askManifest(t, env, "web", 1)
	ask := func(hash, query string) (*http.Response, string) {
		t.Helper()
		resp, body := doSigned(t, env.ts, env.kp, "GET", "/v1/bindings/api/rounds/1/content/"+hash+query, nil, "")
		return resp, string(body)
	}
	for _, f := range m.Files {
		resp, whole := ask(f.Hash, "")
		if sum := sha256.Sum256([]byte(whole)); resp.StatusCode != http.StatusOK || hex.EncodeToString(sum[:]) != f.Hash {
			t.Errorf("%s = %d with other contents", f.Name, resp.StatusCode)
		}
		half := len(whole) / 2
		if resp, rest := ask(f.Hash, fmt.Sprintf("?from=%d", half)); resp.StatusCode != http.StatusOK || rest != whole[half:] ||
			resp.Header.Get(remote.HeaderFileSize) != fmt.Sprint(len(whole)) || resp.ContentLength != int64(len(whole)-half) {
			t.Errorf("%s from %d = %d %q, %v", f.Name, half, resp.StatusCode, rest, resp.Header)
		}
		if resp, rest := ask(f.Hash, fmt.Sprintf("?from=%d", len(whole))); resp.StatusCode != http.StatusOK || rest != "" {
			t.Errorf("%s from its end = %d %q, want nothing", f.Name, resp.StatusCode, rest)
		}
		for _, from := range []string{"-1", "x", fmt.Sprint(len(whole) + 1)} {
			if resp, _ := ask(f.Hash, "?from="+from); resp.StatusCode != http.StatusBadRequest {
				t.Errorf("%s from %s = %d, want 400", f.Name, from, resp.StatusCode)
			}
		}
	}
	// Another round of the same binding has files that this one does not name.
	form, ct := makeRoundForm(t, 2, "# Plan 2", nil)
	next, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/rounds", form, ct)
	requireStatus(t, next, body, http.StatusCreated)
	if err := os.WriteFile(rt.Store.CheckLogPath("api", 2, 1), []byte("of round 2 alone\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	finishRound(t, env, rt, "api", 2)
	settleStreams(t, rt, "api")
	second := askManifest(t, env, "api", 2)
	i := slices.IndexFunc(second.Files, func(f remote.ManifestFile) bool { return f.Bytes == int64(len("of round 2 alone\n")) })
	if i < 0 {
		t.Fatalf("round 2 names %+v", second.Files)
	}
	if resp, _ := ask(second.Files[i].Hash, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a file of round 2 asked for as one of round 1 = %d, want 404", resp.StatusCode)
	}
	for _, f := range web.Files {
		shared := slices.ContainsFunc(m.Files, func(own remote.ManifestFile) bool { return own.Hash == f.Hash })
		if resp, _ := ask(f.Hash, ""); !shared && resp.StatusCode != http.StatusNotFound {
			t.Errorf("a file of web alone = %d, want 404", resp.StatusCode)
		}
	}
	if resp, _ := ask("..%2F..%2Fserver.json", ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a path = %d, want 404", resp.StatusCode)
	}

	report := m.Files[slices.IndexFunc(m.Files, func(f remote.ManifestFile) bool { return f.Name == "001-report.md" })]
	stored, err := filepath.Glob(filepath.Join(db.FilesDir(env.srv.cfg.DB.Dir()), report.Hash[:2], report.Hash+"*"))
	if err != nil || len(stored) != 1 {
		t.Fatalf("the saved report: %v, %v", stored, err)
	}
	if err := os.WriteFile(stored[0], []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, what := range []string{"damaged", "gone"} {
		if resp, body := ask(report.Hash, ""); resp.StatusCode != http.StatusInternalServerError || !strings.Contains(body, "001-report.md") {
			t.Errorf("a %s file = %d %s, want a 500 that names it", what, resp.StatusCode, body)
		}
		_ = os.Remove(stored[0])
	}
}

// TestARoundIsSettledBeforeItIsNamed pins that no manifest is given while a check of the
// round still runs, nor of a round that is open.
func TestARoundIsSettledBeforeItIsNamed(t *testing.T) {
	env := setupTestEnv(t)
	rt, b := closedRound(t, env, "api")
	b.CheckRun = &store.CheckRun{ID: "c1", Round: 1}
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	ask := func(path string) (int, remote.Code) {
		t.Helper()
		resp, body := doSigned(t, env.ts, env.kp, "GET", path, nil, "")
		var refused remote.ErrorBody
		_ = json.Unmarshal(body, &refused)
		return resp.StatusCode, refused.Code
	}
	if status, code := ask("/v1/bindings/api/rounds/1/manifest"); status != http.StatusConflict || code != remote.CodeRoundNotSettled {
		t.Errorf("with a check running = %d %s, want 409 %s", status, code, remote.CodeRoundNotSettled)
	}
	b.CheckRun = nil
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	if status, code := ask("/v1/bindings/api/rounds/1/manifest"); status != http.StatusOK {
		t.Errorf("after it = %d %s, want 200", status, code)
	}
	if status, _ := ask("/v1/bindings/api/rounds/2/manifest"); status != http.StatusNotFound {
		t.Errorf("a round that never ran = %d, want 404", status)
	}
	if status, _ := ask("/v1/bindings/nobody/rounds/1/manifest"); status != http.StatusNotFound {
		t.Errorf("no such binding = %d, want 404", status)
	}
}

// TestARoundsCommitsAreServedAfterItsBranchIsGone takes the branch and the worktree of a
// done binding and fetches the round by its record id: the commit, and what was left
// uncommitted.
func TestARoundsCommitsAreServedAfterItsBranchIsGone(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	rt, b := closedRound(t, env, "api")
	m := askManifest(t, env, "api", 1)
	if len(m.Commits) != 1 || m.Commits[0] != b.Serve.ResultCommit || m.DirtyCommit == "" {
		t.Fatalf("commits = %v and %q, want the round's one and its uncommitted work", m.Commits, m.DirtyCommit)
	}
	if err := teardownServed(ctx, rt, b); err != nil {
		t.Fatal(err)
	}
	if _, err := relevo.Unbind(ctx, rt, "api", true); err != nil {
		t.Fatal(err)
	}
	if again := askManifest(t, env, m.Binding, 1); again.Hash() != m.Hash() {
		t.Errorf("the manifest changed with the branch:\n%+v\n%+v", m, again)
	}
	base := "/v1/bindings/" + m.Binding + "/rounds/1/bundle"
	refs := []string{remote.RoundHeadRef(m.Binding, 1), remote.RoundWorkRef(m.Binding, 1)}
	resp, body := doSigned(t, env.ts, env.kp, "GET", base+"?since="+env.headSHA, nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	heads, err := env.transport.Absorb(ctx, env.clientDir, remote.ContentTypeGitBundle, bytes.NewReader(body), refs)
	if err != nil {
		t.Fatalf("Absorb: %v", err)
	}
	if heads[refs[0]] != m.Commits[0] || heads[refs[1]] != m.DirtyCommit {
		t.Errorf("the bundle brought %v, want %v", heads, m)
	}
	resp, body = doSigned(t, env.ts, env.kp, "GET", base+"?since="+strings.Repeat("0", 40), nil, "")
	requireStatus(t, resp, body, http.StatusUnprocessableEntity)
	resp, body = doSigned(t, env.ts, env.kp, "GET", "/v1/bindings/"+m.Binding+"/rounds/2/bundle", nil, "")
	requireStatus(t, resp, body, http.StatusNotFound)

	for _, ref := range refs {
		if err := env.gitClient.DeleteRef(ctx, b.Serve.BareRepo, ref); err != nil {
			t.Fatal(err)
		}
	}
	resp, body = doSigned(t, env.ts, env.kp, "GET", base, nil, "")
	requireStatus(t, resp, body, http.StatusNoContent)
}

// TestUnbindingKeepsWhatNobodyHas pins that a binding the client takes off the server
// with work in its tree is collected like any other, uncommitted work included.
func TestUnbindingKeepsWhatNobodyHas(t *testing.T) {
	env := setupTestEnv(t)
	_, b := closedRound(t, env, "api")
	before := askManifest(t, env, "api", 1)
	if err := os.WriteFile(filepath.Join(b.Worktree, "last.txt"), []byte("last\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/unbind?force=1", nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	got := unconfirmed(t, env, env.kp)
	if len(got) != 1 || got[0].Binding != before.Binding {
		t.Fatalf("the server waits for %+v, want round 1 of the binding that left", got)
	}
	after := askManifest(t, env, before.Binding, 1)
	if after.DirtyCommit == "" || after.DirtyCommit == before.DirtyCommit {
		t.Fatalf("uncommitted work = %q, want a commit with the last file", after.DirtyCommit)
	}
	if files := runGit(t, b.Serve.BareRepo, "ls-tree", "--name-only", after.DirtyCommit); !strings.Contains(files, "last.txt") {
		t.Errorf("the uncommitted work holds %q, want last.txt in it", files)
	}
	if status, code := postConfirm(t, env, before.Binding, 1, confirmationOf(after.Hash())); status != http.StatusOK {
		t.Errorf("confirming it = %d %s, want 200", status, code)
	}
}

// TestARoundOverTheFileLimitIsOfferedWhole closes a reader's round that is larger than
// policy.artifact_max_mb: the server halts and says so, and offers every file.
func TestARoundOverTheFileLimitIsOfferedWhole(t *testing.T) {
	mb := 1
	env := setupTestEnv(t, func(cfg *Config) { cfg.Policy.ArtifactMaxMB = &mb })
	startReaderRound(t, env, "review")
	rt := env.runtime(t)
	dir := rt.Store.ArtifactDir("review", 1, "reviewer")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, size := range map[string]int{"findings.md": 13, "big.bin": 2 << 20} {
		if err := os.WriteFile(filepath.Join(dir, name), bytes.Repeat([]byte("x"), size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	finishRound(t, env, rt, "review", 1)
	settleStreams(t, rt, "review")
	b, err := rt.Store.Load("review")
	if err != nil {
		t.Fatal(err)
	}
	if want := view.ArtifactCapReason(13+2<<20, 1<<20); b.State != store.StateNeedsYou || !strings.Contains(b.Halt, want) {
		t.Errorf("binding = %s %q, want it halted with %q", b.State, b.Halt, want)
	}
	m := askManifest(t, env, "review", 1)
	i := slices.IndexFunc(m.Files, func(f remote.ManifestFile) bool { return f.Name == "001-reviewer/big.bin" })
	if i < 0 || m.Files[i].Bytes != 2<<20 {
		t.Fatalf("files = %+v, want the large one whole", m.Files)
	}
	if status, code := postConfirm(t, env, "review", 1, confirmationOf(m.Hash())); status != http.StatusOK {
		t.Errorf("confirming it = %d %s, want 200", status, code)
	}
}

// TestEveryWayABindingEndsKeepsItsOpenRound ends a binding whose only round never closed
// in each way there is, and looks a month later: the round waits for its client, with
// its log entries, its files and its commit.
func TestEveryWayABindingEndsKeepsItsOpenRound(t *testing.T) {
	ctx := context.Background()
	for name, end := range map[string]func(t *testing.T, env *testEnv, rt relevo.Runtime){
		"done": func(t *testing.T, _ *testEnv, rt relevo.Runtime) {
			if _, err := relevo.Done(ctx, rt, "api"); err != nil {
				t.Fatal(err)
			}
		},
		"unbound by its client": func(t *testing.T, env *testEnv, _ relevo.Runtime) {
			resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/unbind?force=1", nil, "")
			requireStatus(t, resp, body, http.StatusOK)
		},
		"unbound on the server": func(t *testing.T, env *testEnv, _ relevo.Runtime) {
			if _, err := AdminUnbind(ctx, env.srv, "alice", "api", true); err != nil {
				t.Fatal(err)
			}
		},
		"abandoned": func(t *testing.T, env *testEnv, _ relevo.Runtime) {
			gone, err := GCAbandoned(ctx, env.srv, time.Hour, time.Now().Add(48*time.Hour), false)
			if err != nil || len(gone) != 1 {
				t.Fatalf("GCAbandoned = %+v, %v, want the binding", gone, err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupTestEnv(t)
			form, ct := makeRoundForm(t, 1, "# Plan 1", createAndAbsorb(t, env, "api"))
			resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/rounds", form, ct)
			requireStatus(t, resp, body, http.StatusCreated)
			rt := env.runtime(t)
			b, err := rt.Store.Load("api")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(b.Worktree, "result.txt"), []byte("result\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGit(t, b.Worktree, "add", "result.txt")
			runGit(t, b.Worktree, "commit", "-m", "the work of an open round")
			commit := strings.TrimSpace(runGit(t, b.Worktree, "rev-parse", "HEAD"))
			// Its runner is gone, and the round halted without a close.
			env.runner.setAlive(false)
			b.Builder.PID, b.State, b.Halt = 0, store.StateNeedsYou, "its runner left no report"
			if err := rt.Store.Save(b); err != nil {
				t.Fatal(err)
			}
			settleStreams(t, rt, "api")
			end(t, env, rt)

			base := env.srv.cfg.Now
			for _, after := range []time.Duration{2 * time.Hour, 8 * 24 * time.Hour, 30 * 24 * time.Hour} {
				env.srv.cfg.Now = func() time.Time { return base().Add(after) }
				if err := env.srv.Tick(ctx); err != nil {
					t.Fatal(err)
				}
			}
			env.srv.cfg.Now = base
			waiting := unconfirmed(t, env, env.kp)
			if len(waiting) != 1 || waiting[0].Round != 1 {
				t.Fatalf("the server waits for %+v, want round 1", waiting)
			}
			m := askManifest(t, env, waiting[0].Binding, 1)
			if !slices.Contains(m.Commits, commit) || len(m.Events) == 0 || len(m.Files) == 0 {
				t.Fatalf("manifest = %+v, want commit %s, the log entries and the files", m, commit)
			}
			runGit(t, b.Serve.BareRepo, "rev-list", "--objects", "--quiet", commit)
		})
	}
}
