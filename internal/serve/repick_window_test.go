package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// windowed is a round sent with both candidates whose first carries a window
// around the current time: usable only in it, or never in it.
func windowed(only bool) func(*remote.RoundSettings) {
	now := time.Now().UTC()
	w := []candidate.Window{{From: now.Add(-time.Hour).Format("15:04") + "Z", To: now.Add(time.Hour).Format("15:04") + "Z"}}
	return func(s *remote.RoundSettings) {
		bothCandidates(s)
		s.Candidates[0].Windows = &candidate.Windows{Avoid: w}
		if only {
			s.Candidates[0].Windows = &candidate.Windows{Only: w}
		}
	}
}

func TestServedSendRepicksOnTheServer(t *testing.T) {
	env := setupTestEnv(t)

	createBody, _ := json.Marshal(remote.CreateBindingRequest{
		Name: "api", RepoID: env.repoID, BaseCommit: env.headSHA,
	})
	resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings", createBody, "application/json")
	requireStatus(t, resp, body, http.StatusCreated)
	outRef := "refs/relevo/api/out"
	if err := env.gitClient.UpdateRef(context.Background(), env.clientDir, outRef, env.headSHA, ""); err != nil {
		t.Fatalf("updateRef out: %v", err)
	}
	bundleBytes := snapshotRef(t, env, env.clientDir, outRef)

	formBytes, ct := roundForm(t, 1, "# Round 1 Plan", bundleBytes, testSettings(windowed(true)))
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/rounds", formBytes, ct)
	requireStatus(t, resp, body, http.StatusCreated)
	if got := decodeView(t, body).Candidate; got != "claude/anthropic/haiku" {
		t.Fatalf("round 1 on %q, want claude/anthropic/haiku inside its window", got)
	}
	rt := env.runtime(t)
	finishRound(t, env, rt, "api", 1)

	// The next round is sent with claude excluded at this instant.
	formBytes, ct = roundForm(t, 2, "# Round 2 Plan", bundleBytes, testSettings(windowed(false)))
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/rounds", formBytes, ct)
	requireStatus(t, resp, body, http.StatusCreated)
	if got := decodeView(t, body).Candidate; got != "opencode/anthropic/haiku" {
		t.Errorf("round 2 started on %q, want opencode/anthropic/haiku once claude's window excluded it", got)
	}
	b, err := rt.Store.Load("api")
	if err != nil {
		t.Fatalf("load binding: %v", err)
	}
	if b.BuilderCandidate != "opencode/anthropic/haiku" {
		t.Errorf("stored candidate = %q, want opencode/anthropic/haiku", b.BuilderCandidate)
	}
}
