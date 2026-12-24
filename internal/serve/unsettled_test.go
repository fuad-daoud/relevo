package serve

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

const unsettledToken = "0123456789abcdef"

// leaveStart records a start as a relevo that dies right after would. The runner of these
// tests cannot look for a token, so nobody can tell what became of it.
func leaveStart(t *testing.T, rt relevo.Runtime, r store.RunnerStart) {
	t.Helper()
	r.Token, r.At = unsettledToken, time.Now()
	if err := rt.Store.WithLock(func(tx *store.Tx) error { _, err := tx.RunnerStarting(r); return err }); err != nil {
		t.Fatal(err)
	}
}

func requireUnsettled(t *testing.T, resp *http.Response, body []byte, want string) {
	t.Helper()
	requireStatus(t, resp, body, http.StatusConflict)
	if e := decodeErrorBody(t, body); e.Code != remote.CodeStartUnsettled || !strings.Contains(e.Message, want) || strings.Contains(string(body), unsettledToken) {
		t.Errorf("%s = %+v, want %s that says %q and not the token", resp.Request.URL.Path, e, remote.CodeStartUnsettled, want)
	}
}

// TestAnUnsettledStartIsAConflictOnTheWire: a 500 would tell the client that the server is
// broken, and it is a human who has to look.
func TestAnUnsettledStartIsAConflictOnTheWire(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := sendRound(t, env, env.kp, env.clientDir, env.repoID, env.headSHA, "api", "# Plan A")
	requireCreated(t, resp, body, "A")
	rt := env.runtime(t)
	b, err := rt.Store.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	leaveStart(t, rt, store.RunnerStart{Part: store.PartGate, Binding: &b})

	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/stop", nil, "")
	requireUnsettled(t, resp, body, "relevo unbind api")
	check, _ := json.Marshal(remote.CreateCheckRequest{ID: "c1", Command: "make check"})
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/checks", check, "application/json")
	requireUnsettled(t, resp, body, "relevo unbind api")
	b.State, b.Halt = store.StateNeedsYou, "halted"
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/done", nil, "")
	requireUnsettled(t, resp, body, "relevo unbind api")

	rec := httptest.NewRecorder()
	writeSendError(rec, rt, "api", b, refusal.Classed(relevo.ErrStartUnsettled, "look for it"))
	requireUnsettled(t, withRequest(rec, resp), rec.Body.Bytes(), "look for it")
}

func withRequest(rec *httptest.ResponseRecorder, of *http.Response) *http.Response {
	resp := rec.Result()
	resp.Request = of.Request
	return resp
}

func TestAnUnsettledChainCheckIsAConflictOnTheWire(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := createChain(t, env, "shop")
	requireStatus(t, resp, body, http.StatusCreated)
	rt := env.runtime(t)
	c, err := rt.Store.Chain("shop")
	if err != nil {
		t.Fatal(err)
	}
	row := db.ChainCheckRow{ChainID: c.ID, Run: 1, Step: "check", Result: store.ChainCheckStarting, CreatedAt: time.Now()}
	if err := rt.Store.WithLock(func(tx *store.Tx) error { return tx.ChainCheckPut("shop", row) }); err != nil {
		t.Fatal(err)
	}
	leaveStart(t, rt, store.RunnerStart{Part: store.PartCheck, Chain: "shop", Check: &row})

	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/chains/shop/stop", nil, "")
	requireUnsettled(t, resp, body, "relevo chain --resume --name shop")
	if c, err = rt.Store.Chain("shop"); err != nil || c.Status != string(chain.StatusHalted) {
		t.Fatalf("chain is %s, %v, want halted", c.Status, err)
	}
	c.Reason = "something else"
	if err := rt.Store.WithLock(func(tx *store.Tx) error { return tx.ChainPut(c) }); err != nil {
		t.Fatal(err)
	}
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/chains/shop/done", nil, "")
	requireUnsettled(t, resp, body, "relevo done shop")
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/chains/shop/done", nil, "")
	requireStatus(t, resp, body, http.StatusOK)
}

// TestAnUnsettledMemberIsAConflictOnTheWire: the routes of a binding answer for a member of
// a chain too, with the chain's verbs.
func TestAnUnsettledMemberIsAConflictOnTheWire(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := createChain(t, env, "shop")
	requireStatus(t, resp, body, http.StatusCreated)
	rt := env.runtime(t)
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		c, err := tx.Chain("shop")
		if err != nil {
			return err
		}
		c.Status = string(chain.StatusHalted)
		return tx.ChainPut(c)
	}); err != nil {
		t.Fatal(err)
	}
	b, err := rt.Store.Load("shop")
	if err != nil {
		t.Fatal(err)
	}
	b.State, b.Halt = store.StateNeedsYou, "halted"
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	leaveStart(t, rt, store.RunnerStart{Part: store.PartGate, Binding: &b})
	const want = "relevo chain --resume --name shop"
	check, _ := json.Marshal(remote.CreateCheckRequest{ID: "c1", Command: "make check"})
	for route, req := range map[string][]byte{"stop": nil, "done": nil, "checks": check} {
		resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/shop/"+route, req, "application/json")
		requireUnsettled(t, resp, body, want)
	}
	rec := httptest.NewRecorder()
	writeSendError(rec, rt, "shop", b, refusal.Classed(relevo.ErrChainUnsettled, want))
	requireUnsettled(t, withRequest(rec, resp), rec.Body.Bytes(), want)
}

// TestAnUnbindTellsItsClientOfAProcessItCouldNotStop: the client's human is the one who
// has to look for it, and the server's log is not theirs.
func TestAnUnbindTellsItsClientOfAProcessItCouldNotStop(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := sendRound(t, env, env.kp, env.clientDir, env.repoID, env.headSHA, "api", "# Plan A")
	requireCreated(t, resp, body, "A")
	rt := env.runtime(t)
	b, err := rt.Store.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	leaveStart(t, rt, store.RunnerStart{Part: store.PartGate, Binding: &b})

	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/unbind?force=1", nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	var got remote.UnbindResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.ProcessErr, "the gate of round 1 of api") || strings.Contains(string(body), unsettledToken) {
		t.Errorf("answer %s, want it to name the gate it could not stop and not its token", body)
	}
}

// TestARemovalLogsAProcessItCouldNotStop: no client asks for a binding any more that the
// server removes by itself, so nobody else is told.
func TestARemovalLogsAProcessItCouldNotStop(t *testing.T) {
	for name, remove := range map[string]func(*testing.T, *testEnv) error{
		"collected": func(t *testing.T, env *testEnv) error {
			recordID := confirmBinding(t, env, "api")
			base := env.srv.cfg.Now
			env.srv.cfg.Now = func() time.Time { return base().Add(2 * time.Hour) }
			_, err := env.srv.collectSettled(t.Context())
			requirePurged(t, env, recordID)
			return err
		},
		"abandoned": func(t *testing.T, env *testEnv) error {
			_, err := GCAbandoned(t.Context(), env.srv, time.Hour, time.Now().Add(48*time.Hour), false)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupTestEnv(t)
			seedServedBinding(t, env, "api", store.ServeFacts{RepoID: env.repoID, ClosedRound: 1})
			rt := env.runtime(t)
			b, err := rt.Store.Load("api")
			if err != nil {
				t.Fatal(err)
			}
			leaveStart(t, rt, store.RunnerStart{Part: store.PartGate, Binding: &b})
			var logged bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			if err := remove(t, env); err != nil {
				t.Fatal(err)
			}
			if got := logged.String(); !strings.Contains(got, "may still run") || !strings.Contains(got, "the gate of round 2 of api") || strings.Contains(got, unsettledToken) {
				t.Errorf("log %s, want it to name the gate that could not be stopped and not its token", got)
			}
		})
	}
}
