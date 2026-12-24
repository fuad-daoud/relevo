package serve

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// TestRoundStartUnsupportedTierIs422 pins the send-time mapping: a per-round
// --tier override the harness cannot run is refused 422 invalid, not 500,
// before a process starts.
func TestRoundStartUnsupportedTierIs422(t *testing.T) {
	env := setupTestEnv(t)

	bundleBytes := createAndAbsorb(t, env, "api")
	formBytes, ct := makeRoundFormWithTier(t, 1, "# Round 1 Plan\nDo stuff", "edit", bundleBytes)
	resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/rounds", formBytes, ct)
	requireStatus(t, resp, body, http.StatusUnprocessableEntity)

	var errBody remote.ErrorBody
	_ = json.Unmarshal(body, &errBody)
	if errBody.Code != remote.CodeInvalid {
		t.Fatalf("error code = %q, want %q", errBody.Code, remote.CodeInvalid)
	}
	if !strings.Contains(errBody.Message, harness.ErrTierUnsupported.Error()) {
		t.Fatalf("message = %q, want it to carry %q", errBody.Message, harness.ErrTierUnsupported.Error())
	}

	rt := env.runtime(t)
	b, err := rt.Store.Load("api")
	if err != nil {
		t.Fatalf("load binding: %v", err)
	}
	entries, err := rt.Store.ReadLog("api")
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if remote.RoundStateOf(b, entries) != remote.RoundIdle {
		t.Fatalf("round state = %v, want idle", remote.RoundStateOf(b, entries))
	}
	if n := len(startedSpecs(env)); n != 0 {
		t.Fatalf("runner specs count = %d, want 0", n)
	}
}
