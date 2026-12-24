package serve

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/store"
)

// everyActor applies edit to each actor's settings.
func everyActor(edit func(*remote.RoundSettings)) func(remote.ChainRoundSettings) {
	return func(c remote.ChainRoundSettings) {
		for actor, s := range c {
			edit(&s)
			c[actor] = s
		}
	}
}

// oneActor applies edit to actor's settings alone.
func oneActor(actor string, edit func(*remote.RoundSettings)) func(remote.ChainRoundSettings) {
	return func(c remote.ChainRoundSettings) {
		s := c[actor]
		edit(&s)
		c[actor] = s
	}
}

const spareToken = "claude/third/m"

// withSpare is a second candidate that can run every actor at its first's tier.
func withSpare(s *remote.RoundSettings) {
	s.Candidates = append(s.Candidates, candidate.Candidate{Name: "spare", Harness: "claude", Provider: "third", Model: "m"})
}

func onSpare(s *remote.RoundSettings) {
	withSpare(s)
	s.Candidates = s.Candidates[1:]
}

// securitySettings is testChainSettings with the security step's actor too.
func securitySettings(edits ...func(remote.ChainRoundSettings)) remote.ChainRoundSettings {
	out := testChainSettings()
	out["security"] = testSettings(func(s *remote.RoundSettings) {
		s.Actor, s.ActorDef = "security", roles.Actor{Agent: "security-reviewer"}
	})
	for _, edit := range edits {
		edit(out)
	}
	return out
}

// securityChainRequest is a create with the security step on, so the chain
// reaches all four actors.
func securityChainRequest(t *testing.T, env *testEnv, edits ...func(remote.ChainRoundSettings)) remote.CreateChainRequest {
	t.Helper()
	req := chainWireRequest(t, "shop", env.repoID, env.headSHA)
	req.Workflow = postedWorkflow(t, "default", map[string]string{"scan": "true"})
	req.Settings = securitySettings(edits...)
	return req
}

// closeReader writes the artifact of name's open round and ticks.
func closeReader(t *testing.T, env *testEnv, name, label, body string) {
	t.Helper()
	b := loadServed(t, env, name)
	path := env.runtime(t).Store.OutputPath(name, b.Round, b.WriterRole(), label)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	env.runner.setAlive(false)
	tick(t, env)
}

// tick runs the server's own tick twice: one that closes a round and sends the
// chain's next, and one that admits it.
func tick(t *testing.T, env *testEnv) {
	t.Helper()
	for range 2 {
		if err := env.srv.Tick(context.Background()); err != nil {
			t.Fatalf("tick: %v", err)
		}
	}
}

const (
	chainDoneReport   = "Done.\n\n```relevo\nstatus: done\n```\n"
	chainHaltedReport = "Stopped.\n\n```relevo\nstatus: halted\nhalted_at: \"stuck\"\n```\n"
)

// walkSecurityChain closes every step of a running security chain, with one
// correction, and returns the candidate each member ran with.
func walkSecurityChain(t *testing.T, env *testEnv) map[string]string {
	t.Helper()
	build := func() {
		t.Helper()
		closeChainRoundWith(t, env, env.runtime(t), "shop", loadServed(t, env, "shop").Round, chainDoneReport)
		tick(t, env)
	}
	build()
	closeReader(t, env, "shop-rev", "findings", "No.\n\n```relevo\nverdict: changes\n```\n")
	closeReader(t, env, "shop-plan", "plan", "1. Make the change the review asked for.\n\n```relevo\nstatus: done\n```\n")
	build()
	closeReader(t, env, "shop-rev", "findings", "Yes.\n\n```relevo\nverdict: pass\n```\n")
	closeReader(t, env, "shop-sec", "findings", "Nothing.\n\n```relevo\nfindings: 0\n```\n")
	out := map[string]string{}
	for _, name := range []string{"shop", "shop-rev", "shop-plan", "shop-sec"} {
		out[name] = loadServed(t, env, name).BuilderCandidate
	}
	return out
}

func requireChainStatus(t *testing.T, env *testEnv, want chain.Status) {
	t.Helper()
	c, err := env.runtime(t).Store.Chain("shop")
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != string(want) {
		t.Fatalf("chain = %s (%s), want %s", c.Status, c.Reason, want)
	}
}

func storedChainRounds(t *testing.T, env *testEnv) remote.ChainRoundSettings {
	t.Helper()
	c, err := env.runtime(t).Store.Chain("shop")
	if err != nil {
		t.Fatal(err)
	}
	rounds, err := relevo.ChainRounds(c)
	if err != nil {
		t.Fatal(err)
	}
	return rounds
}

// The server's config names other candidates from the start, it is changed while
// the chain runs, and the server is restarted: every step, the correction and
// the security one too, runs with what was sent.
//
// Mutation: let roundRuntime return rt for a chain's member, and the server's
// own haiku runs.
func TestRunningChainIgnoresLaterEdits(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := postChain(t, env, securityChainRequest(t, env, everyActor(onSpare)))
	requireStatus(t, resp, body, http.StatusCreated)
	tick(t, env)
	before, err := json.Marshal(storedChainRounds(t, env))
	if err != nil {
		t.Fatal(err)
	}

	cfg := env.srv.cfg
	cfg.Candidates, cfg.Registry = nil, nil
	cfg.Policy.Tier = map[string]string{"builder": "read"}
	if env.srv, err = New(cfg); err != nil {
		t.Fatal(err)
	}

	for name, got := range walkSecurityChain(t, env) {
		if got != spareToken {
			t.Errorf("%s ran %q, want %q, which was sent", name, got, spareToken)
		}
	}
	requireChainStatus(t, env, chain.StatusDone)
	for _, spec := range startedSpecs(env) {
		if slices.Contains(spec.Argv, "haiku") {
			t.Errorf("started %v, want only what was sent", spec.Argv)
		}
	}
	if n := len(startedSpecs(env)); n != 6 {
		t.Errorf("%d processes started, want one for each of the six rounds", n)
	}
	if after, err := json.Marshal(storedChainRounds(t, env)); err != nil || string(after) != string(before) {
		t.Errorf("the chain's settings changed while it ran (%v)", err)
	}
}

// A limit in the middle of a chain goes on in the list that was sent, with
// nobody asking the server anything.
func TestServedChainMovesOnInItsOwnList(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := postChain(t, env, securityChainRequest(t, env, everyActor(withSpare)))
	requireStatus(t, resp, body, http.StatusCreated)
	tick(t, env)
	closeChainRoundWith(t, env, env.runtime(t), "shop", 1, chainDoneReport)
	tick(t, env)
	if got := loadServed(t, env, "shop-rev").BuilderCandidate; got != testBuilderToken {
		t.Fatalf("reviewer on %q, want the first that was sent", got)
	}
	limitRunning(t, env, "shop-rev")
	tick(t, env)
	b := loadServed(t, env, "shop-rev")
	if b.BuilderCandidate != spareToken || b.State != store.StateActive || b.Builder.PID == 0 {
		t.Errorf("after the limit the reviewer is %s on %q, want it running on %q", b.State, b.BuilderCandidate, spareToken)
	}
	requireChainStatus(t, env, chain.StatusRunning)

	// A gate may name a provider only the chain has.
	gate, _ := json.Marshal(remote.UnavailableRequest{Token: spareToken, Reason: "limit"})
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/unavailable", gate, "application/json")
	requireStatus(t, resp, body, http.StatusOK)
}

// A resume replaces what the chain runs with by what came with it, for every
// step that follows.
func TestResumedChainUsesCurrentSettings(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := postChain(t, env, securityChainRequest(t, env))
	requireStatus(t, resp, body, http.StatusCreated)
	tick(t, env)
	closeChainRoundWith(t, env, env.runtime(t), "shop", 1, chainHaltedReport)
	requireChainStatus(t, env, chain.StatusHalted)

	resp, body = postResume(t, env, "shop", remote.ChainResumeRequest{Settings: securitySettings(everyActor(onSpare))})
	requireStatus(t, resp, body, http.StatusOK)
	for actor, s := range storedChainRounds(t, env) {
		if len(s.Candidates) != 1 || s.Candidates[0].Provider != "third" {
			t.Errorf("%s candidates = %+v, want what the resume sent", actor, s.Candidates)
		}
	}
	tick(t, env)
	for name, got := range walkSecurityChain(t, env) {
		if got != spareToken {
			t.Errorf("%s ran %q, want %q of the resume", name, got, spareToken)
		}
	}
	requireChainStatus(t, env, chain.StatusDone)
}

// A resume adds the security member. Its round is kept for the binding the sender named
// for it, as those of a create are, and the members that were there keep their links.
func TestAMemberAddedByAResumeIsLinkedToItsSender(t *testing.T) {
	env := setupTestEnv(t)
	ids := func(when string) map[string]string {
		out := map[string]string{}
		for _, actor := range []string{"builder", "reviewer", "lite-planner", "security"} {
			out[actor] = when + actor
		}
		return out
	}
	req := chainWireRequest(t, "shop", env.repoID, env.headSHA)
	req.ClientInstallation, req.ClientActorIDs = "laptop", ids("create-")
	resp, body := postChain(t, env, req)
	requireStatus(t, resp, body, http.StatusCreated)
	tick(t, env)
	closeChainRoundWith(t, env, env.runtime(t), "shop", 1, chainHaltedReport)
	requireChainStatus(t, env, chain.StatusHalted)

	resume := remote.ChainResumeRequest{
		Settings: securitySettings(), Params: map[string]string{"scan": "true"},
		ClientInstallation: "laptop", ClientActorIDs: map[string]string{"": "x"},
	}
	resp, body = postResume(t, env, "shop", resume)
	requireStatus(t, resp, body, http.StatusBadRequest)
	resume.ClientActorIDs = ids("resume-")
	resp, body = postResume(t, env, "shop", resume)
	requireStatus(t, resp, body, http.StatusOK)
	told := map[string]string{}
	for _, m := range decodeChainView(t, body).Members {
		told[m.Name] = m.ClientBindingID
	}
	tick(t, env)
	walkSecurityChain(t, env)

	want := map[string]string{
		"shop": "create-builder", "shop-rev": "create-reviewer", "shop-plan": "create-lite-planner", "shop-sec": "resume-security",
	}
	if !maps.Equal(told, want) {
		t.Errorf("the view names %v, want %v", told, want)
	}
	kept := map[string]string{}
	for _, w := range unconfirmed(t, env, env.kp) {
		kept[w.Name] = w.ClientBindingID
		if w.ClientInstallation != "laptop" {
			t.Errorf("round %d of %s is kept for %q", w.Round, w.Name, w.ClientInstallation)
		}
	}
	if !maps.Equal(kept, want) {
		t.Errorf("the rounds are kept for %v, want %v", kept, want)
	}
}

// The step a resume names is the one the chain goes on at. Without a name it is
// the one it halted on.
func TestServedResumeEntersTheNamedStep(t *testing.T) {
	for _, tc := range []struct{ from, step, member string }{
		{"", "building", chain.MemberBuilder},
		{"review", "reviewing", chain.MemberReviewer},
	} {
		t.Run("from "+tc.from, func(t *testing.T) {
			env := setupTestEnv(t)
			resp, body := createChain(t, env, "shop")
			requireStatus(t, resp, body, http.StatusCreated)
			tick(t, env)
			closeChainRoundWith(t, env, env.runtime(t), "shop", 1, chainHaltedReport)
			requireChainStatus(t, env, chain.StatusHalted)

			resp, body = postResume(t, env, "shop", remote.ChainResumeRequest{Settings: testChainSettings(), From: tc.from})
			requireStatus(t, resp, body, http.StatusOK)
			c, err := env.runtime(t).Store.Chain("shop")
			if err != nil {
				t.Fatal(err)
			}
			if c.Step != tc.step || c.AwaitingMember != tc.member {
				t.Errorf("step %s awaiting %s, want %s awaiting %s", c.Step, c.AwaitingMember, tc.step, tc.member)
			}
		})
	}
}

// A candidate a person named at the start is still named after a round they sent
// to the halted member and after a resume that names nobody, and the chain's
// owner is told so: it is what the next resume is built from.
func TestServedChainKeepsAPinThroughAResume(t *testing.T) {
	env := setupTestEnv(t)
	req := securityChainRequest(t, env, everyActor(withSpare))
	req.Named = []string{"builder"}
	resp, body := postChain(t, env, req)
	requireStatus(t, resp, body, http.StatusCreated)
	requirePins := func(when string) {
		t.Helper()
		resp, body := doSigned(t, env.ts, env.kp, "GET", "/v1/chains/shop", nil, "")
		requireStatus(t, resp, body, http.StatusOK)
		for _, m := range decodeChainView(t, body).Members {
			if want := m.Part == chain.MemberBuilder; m.Pinned != want {
				t.Errorf("%s: %s pinned %t, want %t", when, m.Part, m.Pinned, want)
			}
		}
	}
	requirePins("after the start")
	tick(t, env)
	closeChainRoundWith(t, env, env.runtime(t), "shop", 1, chainHaltedReport)
	requireChainStatus(t, env, chain.StatusHalted)

	sendByHand(t, env, 2)
	requirePins("after a round sent by hand")
	tick(t, env)
	closeChainRoundWith(t, env, env.runtime(t), "shop", 2, chainDoneReport)

	resp, body = postResume(t, env, "shop", remote.ChainResumeRequest{Settings: securitySettings(everyActor(withSpare))})
	requireStatus(t, resp, body, http.StatusOK)
	requirePins("after the resume")
}

// The pin of a member that a limit moved to another candidate is over, and the
// chain's owner is told: its next resume would name the other one for good.
func TestServedChainsPinEndsWithALimit(t *testing.T) {
	env := setupTestEnv(t)
	req := securityChainRequest(t, env, everyActor(withSpare))
	req.Named = []string{"builder"}
	resp, body := postChain(t, env, req)
	requireStatus(t, resp, body, http.StatusCreated)
	tick(t, env)
	limitRunning(t, env, "shop")
	tick(t, env)
	resp, body = doSigned(t, env.ts, env.kp, "GET", "/v1/chains/shop", nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	for _, m := range decodeChainView(t, body).Members {
		if m.Part == chain.MemberBuilder && (m.View.Candidate != spareToken || m.Pinned) {
			t.Errorf("builder on %q pinned %t, want %q and nobody named", m.View.Candidate, m.Pinned, spareToken)
		}
	}
}

// A round that another candidate takes ends the pin: nobody named that one.
func TestServedChainsPinEndsWhenAnotherTakesTheRound(t *testing.T) {
	env := setupTestEnv(t)
	req := securityChainRequest(t, env, everyActor(withSpare))
	req.Named = []string{"builder"}
	resp, body := postChain(t, env, req)
	requireStatus(t, resp, body, http.StatusCreated)
	tick(t, env)
	closeChainRoundWith(t, env, env.runtime(t), "shop", 1, chainHaltedReport)
	limit, _ := json.Marshal(remote.UnavailableRequest{Token: testBuilderToken, Reason: "limit"})
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/unavailable", limit, "application/json")
	requireStatus(t, resp, body, http.StatusOK)

	sendByHand(t, env, 2)
	if b := loadServed(t, env, "shop"); b.BuilderCandidate != spareToken || b.BuilderPinned {
		t.Errorf("builder on %q pinned %t, want %q and nobody named", b.BuilderCandidate, b.BuilderPinned, spareToken)
	}
}

// sendByHand sends round n to the builder of the halted chain shop.
func sendByHand(t *testing.T, env *testEnv, n int) {
	t.Helper()
	outRef := "refs/relevo/shop/out"
	if err := env.gitClient.UpdateRef(context.Background(), env.clientDir, outRef, env.headSHA, ""); err != nil {
		t.Fatal(err)
	}
	form, ct := roundForm(t, n, "# Manual\ncarry on", snapshotRef(t, env, env.clientDir, outRef), testSettings(withSpare))
	resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/shop/rounds", form, ct)
	requireStatus(t, resp, body, http.StatusCreated)
}

// dropChainRounds makes the chain look as an earlier relevo stored it.
func dropChainRounds(t *testing.T, env *testEnv) {
	t.Helper()
	if err := env.runtime(t).Store.WithLock(func(tx *store.Tx) error {
		c, err := tx.Chain("shop")
		if err != nil {
			return err
		}
		c.RoundSettingsJSON = nil
		return tx.ChainPut(c)
	}); err != nil {
		t.Fatal(err)
	}
}

// A chain an earlier relevo started here has no settings. The server's own are
// not its owner's, so its next step stops and says what to do, and the resume
// gives it some.
func TestServedChainStoredWithoutSettingsAsksForAResume(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := createChain(t, env, "shop")
	requireStatus(t, resp, body, http.StatusCreated)
	tick(t, env)
	dropChainRounds(t, env)
	started := len(startedSpecs(env))
	closeChainRoundWith(t, env, env.runtime(t), "shop", 1, chainDoneReport)
	tick(t, env)

	requireChainStatus(t, env, chain.StatusHalted)
	if got := len(startedSpecs(env)); got != started {
		t.Errorf("%d processes started without settings", got-started)
	}
	resp, body = doSigned(t, env.ts, env.kp, "GET", "/v1/chains/shop", nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	if reason := decodeChainView(t, body).Reason; !strings.Contains(reason, "an earlier relevo started it without any") || !strings.Contains(reason, "resume it") {
		t.Errorf("reason = %q, want what is missing and the way out", reason)
	}

	resp, body = postResume(t, env, "shop", remote.ChainResumeRequest{Settings: testChainSettings()})
	requireStatus(t, resp, body, http.StatusOK)
	requireChainStatus(t, env, chain.StatusRunning)
	if len(storedChainRounds(t, env)) != 3 {
		t.Error("the resume stored no settings")
	}
	tick(t, env)
	if got := len(startedSpecs(env)); got != started+1 {
		t.Errorf("%d processes started after the resume, want the reviewer's", got-started)
	}
}

// Every actor's settings are checked, the ones late in the chain too, before
// anything of a chain is stored and before a resume replaces anything.
//
// Mutation: check only the builder in checkChainSettings, and the security
// cases are accepted.
func TestBadChainSettingsStoreNothing(t *testing.T) {
	cases := map[string]struct {
		edits  []func(remote.ChainRoundSettings)
		params map[string]string
		named  []string
		want   string
	}{
		"a permission flag late in the chain": {edits: []func(remote.ChainRoundSettings){oneActor("security", func(s *remote.RoundSettings) {
			s.Candidates[0].ExtraArgs = []string{"--dangerously-skip-permissions"}
		})}, want: "--dangerously-skip-permissions"},
		"a check of one actor": {edits: []func(remote.ChainRoundSettings){oneActor("builder", func(s *remote.RoundSettings) {
			s.Check = "make check"
		})}, want: "a chain's check is a step of its workflow"},
		"another actor under the name": {edits: []func(remote.ChainRoundSettings){oneActor("reviewer", func(s *remote.RoundSettings) {
			s.Actor = "builder"
		})}, want: "names another actor"},
		"an actor too few": {edits: []func(remote.ChainRoundSettings){func(c remote.ChainRoundSettings) {
			delete(c, "lite-planner")
		}}, want: "lite-planner"},
		"an actor too many": {edits: []func(remote.ChainRoundSettings){func(c remote.ChainRoundSettings) {
			s := c["reviewer"]
			s.Actor = "spare"
			c["spare"] = s
		}}, want: "spare"},
		"a login this server has not": {edits: []func(remote.ChainRoundSettings){everyActor(func(s *remote.RoundSettings) {
			s.Logins = map[string][]string{"claude/anthropic": {"work"}}
		})}, want: "this server has no claude login named work"},
		"a name without a member": {named: []string{"ghost"}, want: "ghost"},
		"more than the cap": {edits: []func(remote.ChainRoundSettings){everyActor(func(s *remote.RoundSettings) {
			s.Candidates[0].Model = strings.Repeat("x", remote.MaxChainSettingsBytes/4)
		})}, want: "cap"},
	}
	env := setupTestEnv(t)
	for name, tc := range cases {
		req := securityChainRequest(t, env, tc.edits...)
		req.Named = tc.named
		form, ct := makeChainForm(t, req, nil)
		resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/chains", form, ct)
		if resp.StatusCode < 400 || resp.StatusCode >= 500 || !strings.Contains(string(body), tc.want) {
			t.Errorf("create with %s = %d %.300s, want it refused with %q", name, resp.StatusCode, body, tc.want)
		}
		requireChainAbsent(t, env, "shop")
		requireChainRepoAbsent(t, env)
	}

	resp, body := postChain(t, env, securityChainRequest(t, env))
	requireStatus(t, resp, body, http.StatusCreated)
	tick(t, env)
	closeChainRoundWith(t, env, env.runtime(t), "shop", 1, chainHaltedReport)
	before, err := env.runtime(t).Store.Chain("shop")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range cases {
		resp, body := postResume(t, env, "shop", remote.ChainResumeRequest{Settings: securitySettings(tc.edits...), Named: tc.named})
		if resp.StatusCode < 400 || resp.StatusCode >= 500 || !strings.Contains(string(body), tc.want) {
			t.Errorf("resume with %s = %d %.300s, want it refused with %q", name, resp.StatusCode, body, tc.want)
		}
		after, err := env.runtime(t).Store.Chain("shop")
		if err != nil || string(after.RoundSettingsJSON) != string(before.RoundSettingsJSON) || after.Status != string(chain.StatusHalted) {
			t.Errorf("resume with %s changed the chain: %s (%v)", name, after.Status, err)
		}
	}
}

// A machine from before chains carried their settings gets one sentence that
// says which side to upgrade, and nothing it sent is stored.
func TestAnOlderMachinesChainIsToldToUpgrade(t *testing.T) {
	env := setupTestEnv(t)
	req := chainWireRequest(t, "shop", env.repoID, env.headSHA)
	req.Settings = nil
	form, ct := makeChainForm(t, req, nil)
	resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/chains", form, ct)
	requireStatus(t, resp, body, http.StatusUpgradeRequired)
	const want = "upgrade relevo on the machine that sends the chain"
	if e := decodeErrorBody(t, body); e.Code != remote.CodeVersion || !strings.Contains(e.Message, want) {
		t.Errorf("create answer = %+v, want %q", e, want)
	}
	requireChainAbsent(t, env, "shop")
	requireChainRepoAbsent(t, env)

	resp, body = createChain(t, env, "shop")
	requireStatus(t, resp, body, http.StatusCreated)
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/chains/shop/stop", nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/chains/shop/resume", []byte(`{"reviewer_actor":"reviewer"}`), "application/json")
	requireStatus(t, resp, body, http.StatusUpgradeRequired)
	if e := decodeErrorBody(t, body); e.Code != remote.CodeVersion || !strings.Contains(e.Message, want) {
		t.Errorf("resume answer = %+v, want %q", e, want)
	}
	requireChainStatus(t, env, chain.StatusStopped)
}

// A body that is no chain at all is the sender's to fix.
func TestAChainBodyThatIsNoChainIsRefused(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := createChain(t, env, "shop")
	requireStatus(t, resp, body, http.StatusCreated)
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/chains/shop/stop", nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"not json", `{"params":`, http.StatusBadRequest},
		{"a member this server does not know", `{"round_settings":{"builder":{"actor":"builder","shell":"sh"}}}`, http.StatusUnprocessableEntity},
		{"too long", `{"from":"` + strings.Repeat("x", maxChainResumeBytes) + `"}`, http.StatusRequestEntityTooLarge},
	} {
		resp, out := doSigned(t, env.ts, env.kp, "POST", "/v1/chains/shop/resume", []byte(tc.body), "application/json")
		if resp.StatusCode != tc.want {
			t.Errorf("%s: status = %d, want %d; body: %.300s", tc.name, resp.StatusCode, tc.want, out)
		}
	}
	requireChainStatus(t, env, chain.StatusStopped)
}

// A tier above this server's highest runs at the highest, and the answer says
// so. What was sent is stored as it was, so the limit of the day decides.
func TestAChainsTierAboveTheServersIsLowered(t *testing.T) {
	yolo := oneActor("reviewer", func(s *remote.RoundSettings) { s.ActorDef.Tier = "yolo" })
	env := setupTestEnv(t, func(c *Config) { c.Policy = policy.Policy{MaxTier: "edit"} })
	resp, body := postChain(t, env, securityChainRequest(t, env, yolo))
	requireStatus(t, resp, body, http.StatusCreated)
	const want = "actor reviewer: tier yolo is above this server's highest, so the round runs at edit"
	if got := decodeChainView(t, body).Notice; got != want {
		t.Errorf("notice = %q, want %q", got, want)
	}
	if got := loadServed(t, env, "shop-rev").Tier; got != "edit" {
		t.Errorf("reviewer tier = %q, want edit", got)
	}
	if got := storedChainRounds(t, env)["reviewer"].ActorDef.Tier; got != "yolo" {
		t.Errorf("stored tier = %q, want it as it was sent", got)
	}
	walkSecurityChain(t, env)
	requireChainStatus(t, env, chain.StatusDone)
	for _, spec := range startedSpecs(env) {
		if slices.Contains(spec.Argv, "--dangerously-skip-permissions") {
			t.Errorf("started %v above the server's highest tier", spec.Argv)
		}
	}
}

// The resume answers the same, and a reader whose harness cannot run below yolo
// is refused before the chain starts, not at its step.
func TestAResumedChainsTierIsLoweredToo(t *testing.T) {
	env := setupTestEnv(t, func(c *Config) { c.Policy = policy.Policy{MaxTier: "edit"} })
	onlyYolo := securityChainRequest(t, env, oneActor("security", func(s *remote.RoundSettings) {
		withReplacement(s)
		s.Candidates = s.Candidates[1:]
	}))
	form, ct := makeChainForm(t, onlyYolo, nil)
	resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/chains", form, ct)
	requireStatus(t, resp, body, http.StatusUnprocessableEntity)
	if e := decodeErrorBody(t, body); e.Code != remote.CodeTierAboveMax || !strings.Contains(e.Message, "security") {
		t.Errorf("answer = %+v, want the tier refusal naming the actor", e)
	}
	requireChainAbsent(t, env, "shop")

	resp, body = postChain(t, env, securityChainRequest(t, env))
	requireStatus(t, resp, body, http.StatusCreated)
	tick(t, env)
	closeChainRoundWith(t, env, env.runtime(t), "shop", 1, chainHaltedReport)
	resp, body = postResume(t, env, "shop", remote.ChainResumeRequest{Settings: securitySettings(oneActor("reviewer", func(s *remote.RoundSettings) {
		s.ActorDef.Tier = "yolo"
	}))})
	requireStatus(t, resp, body, http.StatusOK)
	if got := decodeChainView(t, body).Notice; !strings.Contains(got, "actor reviewer: tier yolo is above") {
		t.Errorf("notice of the resume = %q, want the lowered tier", got)
	}
	if got := loadServed(t, env, "shop-rev").Tier; got != "edit" {
		t.Errorf("reviewer tier = %q, want edit", got)
	}
}

// A member whose candidate this server can no longer run gets the next of the
// list at the resume; one a person named is refused instead.
func TestServedResumeMovesOffACandidateThatCannotRun(t *testing.T) {
	installed := []string{"claude", "opencode"}
	env := setupTestEnv(t, func(c *Config) {
		c.HarnessInstalled = func(kind string) bool { return slices.Contains(installed, kind) }
	})
	settings := oneActor("builder", func(s *remote.RoundSettings) {
		withReplacement(s)
		slices.Reverse(s.Candidates)
	})
	for _, named := range [][]string{nil, {"builder"}} {
		installed = []string{"claude", "opencode"}
		req := securityChainRequest(t, env, settings)
		req.Name, req.Named = map[bool]string{true: "shop", false: "pinned"}[named == nil], named
		resp, body := postChain(t, env, req)
		requireStatus(t, resp, body, http.StatusCreated)
		if got := loadServed(t, env, req.Name).BuilderCandidate; got != otherToken {
			t.Fatalf("builder on %q, want %q", got, otherToken)
		}
		tick(t, env)
		closeChainRoundWith(t, env, env.runtime(t), req.Name, 1, chainHaltedReport)
		installed = []string{"claude"}
		resp, body = postResume(t, env, req.Name, remote.ChainResumeRequest{Settings: securitySettings(settings)})
		if named != nil {
			requireStatus(t, resp, body, http.StatusUnprocessableEntity)
			if !strings.Contains(string(body), "opencode is not installed on this server") {
				t.Errorf("refusal = %s, want the reason", body)
			}
			continue
		}
		requireStatus(t, resp, body, http.StatusOK)
		if got := loadServed(t, env, req.Name).BuilderCandidate; got != testBuilderToken {
			t.Errorf("builder on %q after the resume, want %q", got, testBuilderToken)
		}
	}
}

// A member that moves to another candidate at a resume is recorded on that one's
// login, so a limit it meets is kept against the login it ran on.
func TestServedResumeRecordsTheLoginOfTheNewCandidate(t *testing.T) {
	env := setupTestEnv(t, func(c *Config) {
		c.Accounts = account.Set{
			{Name: "work", Harness: account.Claude, Groups: []string{"anthropic"}, ConfigDir: t.TempDir()},
			{Name: "spare", Harness: account.Claude, Groups: []string{"third"}, ConfigDir: t.TempDir()},
		}
	})
	withLogins := func(pool, login string) func(remote.ChainRoundSettings) {
		return everyActor(func(s *remote.RoundSettings) { s.Logins = map[string][]string{pool: {login}} })
	}
	resp, body := postChain(t, env, securityChainRequest(t, env, withLogins("claude/anthropic", "work")))
	requireStatus(t, resp, body, http.StatusCreated)
	tick(t, env)
	closeChainRoundWith(t, env, env.runtime(t), "shop", 1, chainHaltedReport)
	resp, body = postResume(t, env, "shop", remote.ChainResumeRequest{Settings: securitySettings(everyActor(onSpare), withLogins("claude/third", "spare"))})
	requireStatus(t, resp, body, http.StatusOK)
	// The reviewer has not run yet, so nothing but the resume wrote its record.
	if b := loadServed(t, env, "shop-rev"); b.BuilderCandidate != spareToken || b.BuilderAccount != "spare" {
		t.Errorf("reviewer on %q with login %q, want %q with spare", b.BuilderCandidate, b.BuilderAccount, spareToken)
	}
}

// The login a chain names is the one its rounds run on, and neither the answer
// nor what is stored says where the server keeps it.
func TestAChainsNamedLoginIsUsed(t *testing.T) {
	work, home := t.TempDir(), t.TempDir()
	env := setupTestEnv(t, func(c *Config) {
		c.Accounts = account.Set{
			{Name: "home", Harness: account.Claude, Groups: []string{"anthropic"}, ConfigDir: home},
			{Name: "work", Harness: account.Claude, Groups: []string{"anthropic"}, ConfigDir: work},
		}
	})
	resp, body := postChain(t, env, securityChainRequest(t, env, everyActor(func(s *remote.RoundSettings) {
		s.Logins = map[string][]string{"claude/anthropic": {"work"}}
	})))
	requireStatus(t, resp, body, http.StatusCreated)
	tick(t, env)
	for _, name := range []string{"shop", "shop-rev", "shop-plan", "shop-sec"} {
		if got := loadServed(t, env, name).BuilderAccount; got != "work" {
			t.Errorf("%s runs on login %q, want work", name, got)
		}
	}
	specs := startedSpecs(env)
	if len(specs) != 1 || !slices.Contains(specs[0].Env, "CLAUDE_CONFIG_DIR="+work) {
		t.Errorf("started = %+v, want the builder on the work login", specs)
	}
	c, err := env.runtime(t).Store.Chain("shop")
	if err != nil {
		t.Fatal(err)
	}
	_, view := doSigned(t, env.ts, env.kp, "GET", "/v1/chains/shop", nil, "")
	for _, dir := range []string{work, home} {
		if strings.Contains(string(view), dir) || strings.Contains(string(body), dir) || strings.Contains(string(c.RoundSettingsJSON), dir) {
			t.Errorf("the directory of a login is in an answer or in the stored chain: %s", view)
		}
	}
}

// A limit on the first login a chain names starts the round again on the second,
// before the next candidate is asked.
func TestALimitMovesAServedChainToItsNextLogin(t *testing.T) {
	work, home := t.TempDir(), t.TempDir()
	env := setupTestEnv(t, func(c *Config) {
		c.Accounts = account.Set{
			{Name: "home", Harness: account.Claude, Groups: []string{"anthropic"}, ConfigDir: home},
			{Name: "work", Harness: account.Claude, Groups: []string{"anthropic"}, ConfigDir: work},
		}
	})
	resp, body := postChain(t, env, securityChainRequest(t, env, everyActor(withSpare), everyActor(func(s *remote.RoundSettings) {
		s.Logins = map[string][]string{"claude/anthropic": {"work", "home"}}
	})))
	requireStatus(t, resp, body, http.StatusCreated)
	tick(t, env)
	limitRunning(t, env, "shop")
	tick(t, env)
	if b := loadServed(t, env, "shop"); b.BuilderCandidate != testBuilderToken || b.BuilderAccount != "home" {
		t.Errorf("builder on %q with login %q, want %q with home", b.BuilderCandidate, b.BuilderAccount, testBuilderToken)
	}
	specs := startedSpecs(env)
	if len(specs) != 2 || !slices.Contains(specs[0].Env, "CLAUDE_CONFIG_DIR="+work) || !slices.Contains(specs[1].Env, "CLAUDE_CONFIG_DIR="+home) {
		t.Errorf("started = %+v, want the second process on the home login", specs)
	}
}

// reconfigured is the server restarted with edit made to its config.
func reconfigured(t *testing.T, env *testEnv, edit func(*Config)) {
	t.Helper()
	cfg := env.srv.cfg
	edit(&cfg)
	var err error
	if env.srv, err = New(cfg); err != nil {
		t.Fatal(err)
	}
}

// closeWithoutAdmission closes name's open round and leaves the round it opens
// waiting for its start.
func closeWithoutAdmission(t *testing.T, env *testEnv, name, report string) {
	t.Helper()
	rt, round := env.runtime(t), loadServed(t, env, name).Round
	for path, body := range map[string]string{rt.Store.ReportPath(name, round): report, rt.Store.DonePath(name, round): ""} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env.runner.setAlive(false)
	if err := relevo.NewDaemon(rt, env.srv.cfg.Interval).Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
}

// A login this server loses in the middle of a chain is not replaced by one that
// nobody named. A round goes to the next candidate that was sent, also one that
// already waits for its start, and one a person named halts the chain.
func TestServedChainNeverRunsOnAnUnnamedLogin(t *testing.T) {
	for name, tc := range map[string]struct {
		queued bool
		named  []string
	}{
		"between rounds":                {},
		"while a round waits":           {queued: true},
		"between rounds, named":         {named: []string{"builder", "reviewer"}},
		"while a round waits and named": {queued: true, named: []string{"builder", "reviewer"}},
	} {
		t.Run(name, func(t *testing.T) {
			work, spare := t.TempDir(), t.TempDir()
			logins := account.Set{
				{Name: "work", Harness: account.Claude, Groups: []string{"anthropic"}, ConfigDir: work},
				{Name: "home", Harness: account.Claude, Groups: []string{"anthropic"}, ConfigDir: t.TempDir()},
				{Name: "spare", Harness: account.Claude, Groups: []string{"third"}, ConfigDir: spare},
			}
			env := setupTestEnv(t, func(c *Config) { c.Accounts = logins })
			req := securityChainRequest(t, env, everyActor(withSpare), everyActor(func(s *remote.RoundSettings) {
				s.Logins = map[string][]string{"claude/anthropic": {"work"}, "claude/third": {"spare"}}
			}))
			req.Named = tc.named
			resp, body := postChain(t, env, req)
			requireStatus(t, resp, body, http.StatusCreated)
			lose := func() { reconfigured(t, env, func(c *Config) { c.Accounts = logins[1:] }) }
			tick(t, env)
			if !tc.queued {
				lose()
				closeChainRoundWith(t, env, env.runtime(t), "shop", 1, chainDoneReport)
			} else {
				closeWithoutAdmission(t, env, "shop", chainDoneReport)
				if b := loadServed(t, env, "shop-rev"); b.QueuedAt.IsZero() || b.BuilderCandidate != testBuilderToken {
					t.Fatalf("reviewer on %q, queued at %v; want it waiting on the first", b.BuilderCandidate, b.QueuedAt)
				}
				lose()
			}
			tick(t, env)
			const gone = "this server has no claude login named work"
			if tc.named != nil {
				if n := len(startedSpecs(env)); n != 1 {
					t.Errorf("%d processes started without the login", n-1)
				}
				c, err := env.runtime(t).Store.Chain("shop")
				if err != nil {
					t.Fatal(err)
				}
				if b := loadServed(t, env, "shop-rev"); !strings.Contains(b.Halt+c.Reason, gone) || strings.Contains(b.Halt, "spawn failed") || c.Status != string(chain.StatusHalted) {
					t.Errorf("chain = %s (%s), reviewer = %s (%s); want it halted with the reason", c.Status, c.Reason, b.State, b.Halt)
				}
				return
			}
			closeReader(t, env, "shop-rev", "findings", "No.\n\n```relevo\nverdict: changes\n```\n")
			closeReader(t, env, "shop-plan", "plan", "1. Fix it.\n\n```relevo\nstatus: done\n```\n")
			if round := loadServed(t, env, "shop").Round; round != 2 {
				t.Errorf("builder round = %d, want the correction's 2", round)
			}
			specs := startedSpecs(env)
			if len(specs) != 4 {
				t.Fatalf("%d processes started, want 4", len(specs))
			}
			for i, spec := range specs[1:] {
				if !slices.Contains(spec.Env, "CLAUDE_CONFIG_DIR="+spare) {
					t.Errorf("process %d runs without the spare login", i+1)
				}
			}
			for _, member := range []string{"shop", "shop-rev", "shop-plan"} {
				if b := loadServed(t, env, member); b.BuilderCandidate != spareToken || b.BuilderAccount != "spare" {
					t.Errorf("%s on %q with login %q, want %q with spare", member, b.BuilderCandidate, b.BuilderAccount, spareToken)
				}
				entries, err := env.runtime(t).Store.ReadLog(member)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.ContainsFunc(entries, func(e store.LogEntry) bool { return strings.Contains(e.Note, gone) }) {
					t.Errorf("%s: the log does not say why it moved on", member)
				}
			}
		})
	}
}

// What a person sends to a member of a stopped chain is a round of its own, with
// the settings that came with it; the resumed chain runs with the chain's again.
func TestAStoppedChainsMemberRunsWithWhatItIsSent(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := createChain(t, env, "shop")
	requireStatus(t, resp, body, http.StatusCreated)
	rt, b := env.runtime(t), loadServed(t, env, "shop")
	if refs := env.srv.roundRuntime(rt, b).Candidates.Refs(); !slices.Equal(refs, []string{testBuilderToken}) {
		t.Fatalf("a running chain's member runs with %v, want the chain's", refs)
	}
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/chains/shop/stop", nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	if err := env.srv.storeSettings(rt.Store, "shop", b.Round, testSettings(onSpare)); err != nil {
		t.Fatal(err)
	}
	if refs := env.srv.roundRuntime(rt, b).Candidates.Refs(); !slices.Equal(refs, []string{spareToken}) {
		t.Errorf("a stopped chain's member runs with %v, want what was sent to it", refs)
	}
	if refs := env.srv.roundRuntime(rt, loadServed(t, env, "shop-rev")).Candidates.Refs(); !slices.Equal(refs, []string{testBuilderToken}) {
		t.Errorf("a stopped chain's reviewer runs with %v, want the chain's", refs)
	}

	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		c, err := tx.Chain("shop")
		if err != nil {
			return err
		}
		c.Status = string(chain.StatusRunning)
		return tx.ChainPut(c)
	}); err != nil {
		t.Fatal(err)
	}
	if refs := env.srv.roundRuntime(rt, b).Candidates.Refs(); !slices.Equal(refs, []string{testBuilderToken}) {
		t.Errorf("the member of a chain that runs again runs with %v, want the chain's", refs)
	}
}

// The agents of a round that never closed go with its chain.
func TestDoneChainRemovesAHaltedRoundsAgents(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := postChain(t, env, securityChainRequest(t, env, oneActor("builder", func(s *remote.RoundSettings) {
		withReplacement(s)
		withOwnAgent(s)
		s.Candidates = s.Candidates[1:]
	})))
	requireStatus(t, resp, body, http.StatusCreated)
	tick(t, env)
	agents := filepath.Join(env.runtime(t).Store.Dir("shop"), ".agents")
	if _, err := os.Stat(agents); err != nil {
		t.Fatalf("the open round has no agent files: %v", err)
	}
	rt, b := env.runtime(t), loadServed(t, env, "shop")
	b.State, b.Halt, b.Builder.PID = store.StateNeedsYou, "stuck", 0
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		c, err := tx.Chain("shop")
		if err != nil {
			return err
		}
		c.Status = string(chain.StatusHalted)
		if err := tx.ChainPut(c); err != nil {
			return err
		}
		return tx.Save(b)
	}); err != nil {
		t.Fatal(err)
	}
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/chains/shop/done", nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	if _, err := os.Stat(agents); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the agent files outlive their chain: %v", err)
	}
}

// What this server lacks is said for the actor that needs it, before the chain
// starts.
func TestAChainThisServerCannotRunIsRefused(t *testing.T) {
	env := setupTestEnv(t, func(cfg *Config) {
		cfg.HarnessInstalled = func(kind string) bool { return kind == "claude" }
	})
	form, ct := makeChainForm(t, securityChainRequest(t, env, oneActor("security", func(s *remote.RoundSettings) {
		withReplacement(s)
		s.Candidates = s.Candidates[1:]
	})), nil)
	resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/chains", form, ct)
	requireStatus(t, resp, body, http.StatusUnprocessableEntity)
	if !strings.Contains(string(body), "opencode is not installed on this server") {
		t.Errorf("refusal = %s, want the reason", body)
	}
	requireChainAbsent(t, env, "shop")
}
