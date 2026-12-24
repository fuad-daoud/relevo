package serve

import (
	"net/http"
	"os"
	"sync/atomic"
	"testing"
)

// TestCreateChainAfterADeathCutsAgain: a create that died between the cut and the save left
// its worktree and branch, and the same create again is not refused for them. A branch with a
// commit on it is.
func TestCreateChainAfterADeathCutsAgain(t *testing.T) {
	for name, wantStatus := range map[string]int{"as it was cut": http.StatusCreated, "with a commit": http.StatusConflict} {
		t.Run(name, func(t *testing.T) {
			// Set before the server is there and reset once it is closed: a handler reads it.
			var died atomic.Bool
			t.Cleanup(func() { chainCreateSeam = nil })
			chainCreateSeam = func() {
				if died.CompareAndSwap(false, true) {
					panic(http.ErrAbortHandler)
				}
			}
			env := setupTestEnv(t)
			form, ct := makeChainForm(t, chainWireRequest(t, "shop", env.repoID, env.headSHA), chainBundle(t, env, env.clientDir, env.headSHA, "shop"))
			if resp, err := env.ts.Client().Do(signedPost(t, env.ts, env.kp, "/v1/chains", form, ct)); err == nil {
				_ = resp.Body.Close()
				t.Fatalf("the create that died answered %d", resp.StatusCode)
			}
			tree := env.runtime(t).Store.WorktreePath("shop")
			if _, err := os.Stat(tree); err != nil {
				t.Fatalf("the create did not die after the cut: %v", err)
			}
			if wantStatus == http.StatusConflict {
				runGit(t, tree, "commit", "--allow-empty", "-m", "work")
			}

			resp, body := createChain(t, env, "shop")
			requireStatus(t, resp, body, wantStatus)
			if _, err := os.Stat(tree); err != nil {
				t.Errorf("the worktree: %v", err)
			}
			env.runner.mu.Lock()
			defer env.runner.mu.Unlock()
			if n := len(env.runner.specs); wantStatus == http.StatusCreated && n != 1 {
				t.Errorf("%d processes were started, want 1", n)
			}
		})
	}
}
