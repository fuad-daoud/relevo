package serve

import (
	"context"
	"net/http"
	"testing"

	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// TestAClientsStopCancelsAnOwedRepair pins that a client can stop the repair round that a
// server which died after the close still owes, whether or not the close is recorded, and
// that the answer does not call it a round that was killed.
func TestAClientsStopCancelsAnOwedRepair(t *testing.T) {
	for name, tc := range map[string]struct {
		recorded int
		state    remote.RoundState
	}{
		"the close is not recorded": {0, remote.RoundIdle},
		"the close is recorded":     {1, remote.RoundClosed},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupTestEnv(t)
			resp, body := sendRound(t, env, env.kp, env.clientDir, env.repoID, env.headSHA, "api", "# Plan A")
			requireCreated(t, resp, body, "A")
			rt := env.runtime(t)
			b := loadBinding(t, rt, "api")
			closeRound(t, rt, "api", b.Builder.PID, env.runner)
			closing := rt
			if tc.recorded == 0 {
				closing.CloseServedRound = nil
			}
			if err := rt.Store.WithLock(func(tx *store.Tx) error {
				next, err := relevo.Reconcile(context.Background(), closing, tx, b)
				if err != nil {
					return err
				}
				next.Regate, next.OwedRepair = 1, 1
				return tx.Save(next)
			}); err != nil {
				t.Fatal(err)
			}
			if b = loadBinding(t, rt, "api"); b.Round != 2 || b.Serve.ClosedRound != tc.recorded {
				t.Fatalf("round %d with %d recorded, want round 1 closed and %d recorded", b.Round, b.Serve.ClosedRound, tc.recorded)
			}

			resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/stop", nil, "")
			requireStatus(t, resp, body, http.StatusOK)
			if view := decodeView(t, body); view.Stopped != relevo.StopActionCancelled || view.Round != 2 || view.RoundState != tc.state {
				t.Errorf("the stop answers round %d %s, stopped %q; want round 2 %s, stopped %q", view.Round, view.RoundState, view.Stopped, tc.state, relevo.StopActionCancelled)
			}
			if b = loadBinding(t, rt, "api"); b.OwedRepair != 0 {
				t.Errorf("the server still owes the repair of round %d", b.OwedRepair)
			}

			resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/stop", nil, "")
			requireStatus(t, resp, body, http.StatusConflict)
			if e := decodeErrorBody(t, body); e.Code != remote.CodeNothingToStop {
				t.Errorf("a second stop answers %+v, want %s", e, remote.CodeNothingToStop)
			}
		})
	}
}

func loadBinding(t *testing.T, rt relevo.Runtime, name string) store.Binding {
	t.Helper()
	b, err := rt.Store.Load(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
