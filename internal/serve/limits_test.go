package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/machinesync"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/store"
)

const serverLoginDir = "/srv/logins"

// withLogins gives the server two claude logins.
func withLogins(cfg *Config) {
	cfg.Installation = installation.Installation{ID: "01ZEN"}
	cfg.Audiences = append(cfg.Audiences, remote.HostAudience("127.0.0.1"))
	cfg.Accounts = account.Set{
		{Name: "work", Harness: account.Claude, Groups: []string{"anthropic"}, ConfigDir: serverLoginDir + "/work"},
		{Name: "theirs", Harness: account.Claude, Groups: []string{"anthropic"}, ConfigDir: serverLoginDir + "/theirs"},
	}
}

// asWork sends a round that may use the login work alone.
func asWork(s *remote.RoundSettings) {
	s.Logins = map[string][]string{remote.LoginPool("claude", "anthropic"): {"work"}}
}

// limitedServer is a server where a round of the client's hit a limit and switched.
func limitedServer(t *testing.T, edits ...func(*remote.RoundSettings)) *testEnv {
	t.Helper()
	env := setupTestEnv(t, withLogins)
	// With its list open already, the server would tell of the limit by itself.
	if _, err := env.srv.cfg.DB.ListOpen(time.Now()); err != nil {
		t.Fatal(err)
	}
	resp, body := startSent(t, env, "api", testSettings(append(edits, withReplacement)...))
	requireStatus(t, resp, body, http.StatusCreated)
	limitRunning(t, env, "api")
	tick(t, env)
	if n := len(startedSpecs(env)); n != 2 {
		t.Fatalf("%d processes started, want the one that hit the limit and its replacement", n)
	}
	return env
}

func viewOf(t *testing.T, env *testEnv, kp keys.Keypair, name string) (remote.BindingView, string) {
	t.Helper()
	resp, body := doSigned(t, env.ts, kp, "GET", "/v1/bindings/"+name, nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	return decodeView(t, body), string(body)
}

// pollingMachine is the client's own machine, with a binding whose round runs on the
// server.
func pollingMachine(t *testing.T, env *testEnv) relevo.Runtime {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "stores")
	d, err := db.Open(dir, db.Options{Machine: "01LAPTOP", Label: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	set, err := builderCandidateSet(t)
	if err != nil {
		t.Fatal(err)
	}
	rt := relevo.Runtime{
		Store:      store.NewShared(t.TempDir(), "", d),
		Candidates: set,
		Accounts:   account.Set{{Name: "work", Harness: account.Claude, Groups: []string{"anthropic"}, ConfigDir: "/home/me/.claude-work"}},
		Gates:      availability.MachineGates(d),
		History:    d,
		Now:        time.Now,
		Remote:     client.New(remote.Servers{"zen": {URL: env.ts.URL, Insecure: true}}, env.kp, time.Now),
	}
	if err := rt.Store.Save(store.Binding{
		Name: "api", CWD: env.clientDir, Repo: env.clientDir, Branch: "relevo/api", Round: 1, State: store.StateActive,
		Builder: store.Endpoint{Mode: store.ModeRemote, Server: "zen"},
	}); err != nil {
		t.Fatal(err)
	}
	return rt
}

func limitEntriesOf(t *testing.T, d *db.DB) (out []entry.Entry) {
	t.Helper()
	for _, e := range dbtest.Entries(t, d) {
		if e.Kind == entry.KindLimit {
			out = append(out, e)
		}
	}
	return out
}

// TestServerLimitReachesTheOtherMachine follows a limit from the round that hit it on the
// server over the machine that sent the round to the owner's other machine, which has only
// the first one's list to learn from.
func TestServerLimitReachesTheOtherMachine(t *testing.T) {
	env := limitedServer(t, asWork)
	laptop := pollingMachine(t, env)
	for range 3 {
		if _, err := relevo.SyncRemote(context.Background(), laptop); err != nil {
			t.Fatal(err)
		}
	}
	told := limitEntriesOf(t, laptop.History)
	if len(told) != 1 || told[0].Key != "/anthropic@work" {
		t.Fatalf("the machine tells %+v, want the one limit once", told)
	}

	other := machineThatGot(t, laptop.History)
	got, err := availability.MachineGates(other).Ledger()
	if err != nil {
		t.Fatal(err)
	}
	until, gated := got.LimitedUntil("anthropic@work", time.Now())
	if left := time.Until(until); !gated || left < time.Hour || left > 2*time.Hour {
		t.Errorf("on the other machine the login is gated = %t until %v, want about two hours", gated, until)
	}
}

// machineThatGot is the owner's other machine after an exchange: it knows the first one and took
// every entry of its list.
func machineThatGot(t *testing.T, from *db.DB) *db.DB {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "stores")
	d, err := db.Open(dir, db.Options{Machine: "01DESKTOP", Label: "desktop"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	files, err := filestore.Open(db.FilesDir(dir))
	if err != nil {
		t.Fatal(err)
	}
	heads, err := changes.Heads(from)
	if err != nil || len(heads) != 1 {
		t.Fatalf("the lists of the first machine = %+v, %v, want its own", heads, err)
	}
	if err := d.Tx(func(tx *db.Tx) error {
		return tx.MachinePair(time.Now(), heads[0].Machine, "laptop", heads[0].PublicKey)
	}); err != nil {
		t.Fatal(err)
	}
	all, err := changes.Read(from, heads[0].List, 0, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range all {
		out, err := machinesync.Receive(machinesync.Deps{DB: d, Peers: d, Files: files, Config: config.Open(d), Now: time.Now}, e)
		if err != nil || out.State != machinesync.Applied {
			t.Fatalf("entry %d (%s %s) = %+v, %v", e.Number, e.Kind, e.Key, out, err)
		}
	}
	return d
}

// TestServerRefusesToSync pins what keeps a server out of the machines' exchange: it has
// no such route and no peer, and a limit of a client's round is in no list of its own.
func TestServerRefusesToSync(t *testing.T) {
	env := limitedServer(t, asWork)
	for _, method := range []string{"GET", "POST"} {
		if resp, body := doSigned(t, env.ts, env.kp, method, "/v1/sync", nil, ""); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s /v1/sync = %d %s, want not found", method, resp.StatusCode, body)
		}
	}
	if told := limitEntriesOf(t, env.srv.cfg.DB); len(told) != 0 {
		t.Errorf("the server's list tells of %+v, want no limit", told)
	}
	raw := dbtest.RawOpen(t, db.SharedPath(env.srv.cfg.DB.Dir()))
	var limits, machines int
	if err := raw.QueryRow(`SELECT (SELECT COUNT(*) FROM usage_limit WHERE scope = 'serve'), (SELECT COUNT(*) FROM machine WHERE id <> '01SERVER')`).Scan(&limits, &machines); err != nil {
		t.Fatal(err)
	}
	if limits != 1 || machines != 0 {
		t.Errorf("%d limits and %d other machines stored, want the limit alone", limits, machines)
	}
}

// TestAClientIsToldOfItsOwnLimits pins what an answer carries: the limit that the caller's
// round hit, on the login it ran on before the switch, in every answer until it ends, also
// those of a server that was restarted, and nothing that only the server knows.
func TestAClientIsToldOfItsOwnLimits(t *testing.T) {
	env := limitedServer(t, asWork)
	bob := addOwner(t, env, "bob")
	resp, body := sendRound(t, env, bob.kp, bob.clientDir, bob.repoID, bob.headSHA, "api", "# Plan 1")
	requireStatus(t, resp, body, http.StatusCreated)

	first, text := viewOf(t, env, env.kp, "api")
	if len(first.Limits) != 1 || first.LimitsAt.IsZero() {
		t.Fatalf("limits = %+v at %v, want one", first.Limits, first.LimitsAt)
	}
	got := first.Limits[0]
	if got.Provider != "anthropic" || got.Account != "work" || got.Binding != "api" || got.Kind != "rate_limited" || !got.Until.After(got.HitAt) {
		t.Errorf("limit = %+v", got)
	}
	for _, private := range []string{serverLoginDir, "theirs", "session limit", string(bob.id)} {
		if strings.Contains(text, private) {
			t.Errorf("the answer holds %q:\n%s", private, text)
		}
	}
	if theirs, _ := viewOf(t, env, bob.kp, "api"); len(theirs.Limits) != 0 || !theirs.LimitsAt.IsZero() {
		t.Errorf("another client is told %+v", theirs.Limits)
	}

	again, err := New(env.srv.cfg)
	if err != nil {
		t.Fatal(err)
	}
	b := loadServed(t, env, "api")
	view := again.servedView(env.runtime(t), b, nil)
	if len(view.Limits) != 1 || view.Limits[0] != got {
		t.Errorf("after a restart the limits are %+v, want %+v again", view.Limits, got)
	}

	ended := env.srv.cfg
	ended.Now = func() time.Time { return got.Until.Add(time.Minute) }
	later, err := New(ended)
	if err != nil {
		t.Fatal(err)
	}
	if view := later.servedView(env.runtime(t), b, nil); len(view.Limits) != 0 || !view.LimitsAt.IsZero() {
		t.Errorf("once it ended the limits are %+v at %v, want none", view.Limits, view.LimitsAt)
	}

	clear := func(string) bool { return true }
	if n, err := env.srv.gates.Clear(clear, availability.Event{At: time.Now(), Kind: availability.Cleared, Provider: "anthropic"}); err != nil || n != 1 {
		t.Fatalf("Clear = %d, %v", n, err)
	}
	if view, _ := viewOf(t, env, env.kp, "api"); len(view.Limits) != 0 {
		t.Errorf("limits after it ended = %+v, want none", view.Limits)
	}
}

// TestAServersLoginStaysItsOwn pins that a client which named no login is not told a limit
// of the one its round ran on: that quota is the server's.
func TestAServersLoginStaysItsOwn(t *testing.T) {
	env := limitedServer(t)
	l, err := availability.LoadLedger(env.srv.gates)
	if err != nil || len(l.Entries) != 1 || l.Entries[0].Subject == "anthropic" {
		t.Fatalf("ledger = %+v, %v, want the limit of a login", l.Entries, err)
	}
	if view, _ := viewOf(t, env, env.kp, "api"); len(view.Limits) != 0 {
		t.Errorf("the client is told %+v", view.Limits)
	}
}

// TestALimitAClientForwardedIsToldToNobody pins that only what a round hit is told: an
// entry a person made is nobody's round's.
func TestALimitAClientForwardedIsToldToNobody(t *testing.T) {
	env := setupTestEnv(t, withLogins)
	resp, body := startSent(t, env, "api", testSettings(asWork))
	requireStatus(t, resp, body, http.StatusCreated)
	forward, _ := json.Marshal(remote.UnavailableRequest{Token: "anthropic", Reason: "quota"})
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/unavailable", forward, "application/json")
	requireStatus(t, resp, body, http.StatusOK)
	if view, _ := viewOf(t, env, env.kp, "api"); len(view.Limits) != 0 {
		t.Errorf("the client is told %+v", view.Limits)
	}
	var ownerless remote.BindingView
	if env.srv.tellLimits(&ownerless, ""); len(ownerless.Limits) != 0 {
		t.Errorf("a round of no client is told %+v", ownerless.Limits)
	}
}

// TestAChainsMembersCarryTheLimits pins the answer about a chain, which is all its machine
// asks for.
func TestAChainsMembersCarryTheLimits(t *testing.T) {
	env := setupTestEnv(t, withLogins)
	resp, body := createChain(t, env, "shop")
	requireStatus(t, resp, body, http.StatusCreated)
	now := time.Now()
	for _, owner := range []string{string(env.id), "somebody-else"} {
		if err := env.srv.gates.Record(availability.Entry{
			Kind: availability.RateLimited, Subject: "anthropic@work", At: now, Until: now.Add(time.Hour), Source: "relevo", Binding: "shop", Owner: owner,
		}); err != nil {
			t.Fatal(err)
		}
	}
	resp, body = doSigned(t, env.ts, env.kp, "GET", "/v1/chains/shop", nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	for _, m := range decodeChainView(t, body).Members {
		if len(m.View.Limits) != 1 || m.View.LimitsAt.IsZero() {
			t.Errorf("member %s carries %+v, want the client's one limit", m.Part, m.View.Limits)
		}
	}
}

// TestAChainsMachineIsToldOfTheLoginItNamed pins that a member's round, which runs with the
// settings of its own actor, says whose login hit the limit as a round of its own does.
func TestAChainsMachineIsToldOfTheLoginItNamed(t *testing.T) {
	env := setupTestEnv(t, withLogins)
	resp, body := postChain(t, env, securityChainRequest(t, env, everyActor(withSpare), everyActor(asWork)))
	requireStatus(t, resp, body, http.StatusCreated)
	tick(t, env)
	limitRunning(t, env, "shop")
	tick(t, env)
	resp, body = doSigned(t, env.ts, env.kp, "GET", "/v1/chains/shop", nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	members := decodeChainView(t, body).Members
	if len(members) == 0 || len(members[0].View.Limits) != 1 {
		t.Fatalf("members = %+v, want the limit of the first one's round", members)
	}
	if l := members[0].View.Limits[0]; l.Account != "work" || l.Binding != "shop" {
		t.Errorf("limit = %+v, want that of login work", l)
	}
}

// TestAnAnswerOutlivesLimitsThatCannotBeRead pins that a client still gets its round's news
// from a server whose own ledger is broken.
func TestAnAnswerOutlivesLimitsThatCannotBeRead(t *testing.T) {
	env := limitedServer(t, asWork)
	raw := dbtest.RawOpen(t, db.SharedPath(env.srv.cfg.DB.Dir()))
	if _, err := raw.Exec(`UPDATE usage_limit SET value = '{}'`); err != nil {
		t.Fatal(err)
	}
	if view, _ := viewOf(t, env, env.kp, "api"); len(view.Limits) != 0 || view.Round != 1 {
		t.Errorf("view = %+v, want the round and no limits", view)
	}
}

// TestALoginIsSentByNameForItsOwnCandidate pins which logins a round's settings name.
func TestALoginIsSentByNameForItsOwnCandidate(t *testing.T) {
	env := setupTestEnv(t, withLogins)
	rt, err := env.srv.runtimeWith(env.runtime(t), testSettings(asWork, func(s *remote.RoundSettings) {
		s.Candidates = append(s.Candidates, candidate.Candidate{Name: "distant", Harness: "claude", Provider: "far", Model: "m"})
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		token, login string
		want         bool
	}{
		{testBuilderToken, "work", true},
		{testBuilderToken, "theirs", false},
		{"claude/far/m", "work", false},
		{"no candidate", "work", false},
	} {
		if got := rt.LoginSent(tc.token, tc.login); got != tc.want {
			t.Errorf("LoginSent(%q, %q) = %t, want %t", tc.token, tc.login, got, tc.want)
		}
	}
}
