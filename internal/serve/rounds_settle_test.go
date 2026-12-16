package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/pathscope"
	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
)

// The second candidate of bothCandidates, and of withReplacement.
const (
	replacementToken = "opencode/anthropic/haiku"
	otherToken       = "opencode/other/m"
)

// startSent creates binding name and starts round 1 with settings.
func startSent(t *testing.T, env *testEnv, name string, settings remote.RoundSettings, fields ...formField) (*http.Response, []byte) {
	t.Helper()
	bundle := createAndAbsorb(t, env, name)
	form, ct := roundForm(t, 1, "# Plan 1", bundle, settings, fields...)
	return doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/"+name+"/rounds", form, ct)
}

// requireNothingStarted checks that a refused start left no settings, no round
// and no process.
func requireNothingStarted(t *testing.T, env *testEnv, name string) {
	t.Helper()
	rt := env.runtime(t)
	if _, err := rt.Store.ReadFile(settingsPath(rt.Store, name, 1)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("settings of a refused round: err = %v, want none stored", err)
	}
	entries, err := rt.Store.ReadLog(name)
	if err != nil || len(entries) != 0 {
		t.Errorf("log of a refused round = %+v (%v), want none", entries, err)
	}
	if n := len(startedSpecs(env)); n != 0 {
		t.Errorf("%d processes started", n)
	}
}

func loadServed(t *testing.T, env *testEnv, name string) store.Binding {
	t.Helper()
	b, err := env.runtime(t).Store.Load(name)
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	return b
}

func noteOf(t *testing.T, env *testEnv, name string, kind store.Kind) string {
	t.Helper()
	entries, err := env.runtime(t).Store.ReadLog(name)
	if err != nil {
		t.Fatal(err)
	}
	var notes []string
	for _, e := range entries {
		if e.Kind == kind {
			notes = append(notes, e.Note)
		}
	}
	return strings.Join(notes, "\n")
}

// Mutation: make SentArgsRefusal answer "" for anything but yolo, or drop the
// check from RoundSettings.Validate, and this goes red.
func TestPermissionFlagsAreRefusedAtEveryTier(t *testing.T) {
	tiers := []harness.Tier{harness.TierHarness, harness.TierRead, harness.TierEdit, harness.TierYolo}
	checked := 0
	for _, h := range harness.All() {
		if len(h.PermissionFlags()) == 0 {
			t.Errorf("%s knows no permission flag", h.Kind)
		}
		for _, flag := range h.PermissionFlags() {
			for _, tier := range tiers {
				for _, extra := range [][]string{{flag}, {flag + "=x"}, {"--verbose", flag, "x"}} {
					s := testSettings(func(s *remote.RoundSettings) {
						s.ActorDef.Tier = string(tier)
						s.Candidates = append(s.Candidates, candidate.Candidate{
							Name: "sly", Harness: h.Kind, Provider: "p", Model: "m", Tier: string(tier), ExtraArgs: extra,
						})
					})
					if err := validateRoundSettings(s, ServerLimits{MaxTier: harness.TierYolo}); !errors.Is(err, remote.ErrBadSettings) {
						t.Errorf("%s %q at %s: err = %v, want it refused", h.Kind, extra, tier, err)
					}
					checked++
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("nothing was checked")
	}

	env := setupTestEnv(t)
	resp, body := startSent(t, env, "api", testSettings(func(s *remote.RoundSettings) {
		s.Candidates[0].ExtraArgs = []string{"--dangerously-skip-permissions"}
	}))
	requireStatus(t, resp, body, http.StatusUnprocessableEntity)
	requireNothingStarted(t, env, "api")
}

// Mutation: let roundRuntime return rt with its candidates when the settings
// are missing or unreadable, and the server's own haiku runs.
func TestServerNeverUsesItsOwnCandidates(t *testing.T) {
	onlyClaude := func(cfg *Config) {
		cfg.HarnessInstalled = func(kind string) bool { return kind == "claude" }
	}
	onlyOpencode := testSettings(func(s *remote.RoundSettings) {
		bothCandidates(s)
		s.Candidates = s.Candidates[1:]
	})

	env := setupTestEnv(t, onlyClaude)
	resp, body := startSent(t, env, "api", onlyOpencode)
	requireStatus(t, resp, body, http.StatusUnprocessableEntity)
	if !strings.Contains(string(body), "opencode is not installed on this server") {
		t.Errorf("refusal = %s, want the reason", body)
	}
	requireNothingStarted(t, env, "api")

	// A server with no candidate at all runs what was sent.
	bare := setupTestEnv(t, func(cfg *Config) { cfg.Candidates, cfg.Registry = nil, nil })
	resp, body = startSent(t, bare, "api", onlyOpencode)
	requireStatus(t, resp, body, http.StatusCreated)
	if got := decodeView(t, body).Candidate; got != replacementToken {
		t.Errorf("candidate = %q, want %q", got, replacementToken)
	}

	// Settings lost, damaged or never sent leave a round with none.
	rt := bare.runtime(t)
	b := loadServed(t, bare, "api")
	own, err := builderCandidateSet(t)
	if err != nil {
		t.Fatal(err)
	}
	rt.Candidates = own
	if refs := bare.srv.roundRuntime(rt, b).Candidates.Refs(); !slices.Equal(refs, []string{replacementToken}) {
		t.Fatalf("round runs with %v, want what was sent", refs)
	}
	if err := os.WriteFile(settingsPath(rt.Store, "api", 1), []byte(`{"actor":`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, damage := range []func(){
		func() {},
		func() { _ = os.Remove(settingsPath(rt.Store, "api", 1)) },
	} {
		damage()
		bare.srv.settings.drop(rt.Store.Dir("api"))
		if refs := bare.srv.roundRuntime(rt, b).Candidates.Refs(); len(refs) != 0 {
			t.Errorf("without readable settings the round runs with %v", refs)
		}
	}
}

// The reviewer a round asks for at its close is an actor of its own, and the
// settings name one actor. Its absence is in the round's log; this server's own
// reviewer is never started for it.
func TestNoReviewerOfTheServerReadsASentRound(t *testing.T) {
	env := setupTestEnv(t, func(c *Config) {
		c.Policy = policy.Policy{Verify: &policy.VerifyPolicy{Default: true}}
	})
	for _, name := range []string{"bydefault", "asked"} {
		fields := optional("verify", map[string]string{"asked": "1"}[name])
		resp, body := startSent(t, env, name, testSettings(), fields...)
		requireStatus(t, resp, body, http.StatusCreated)
		rt := env.runtime(t)
		if !loadServed(t, env, name).RoundVerify {
			t.Fatalf("%s: the round asks for no reviewer", name)
		}
		started := len(startedSpecs(env))
		finishRound(t, env, rt, name, 1)
		if got := startedSpecs(env); len(got) != started {
			t.Errorf("%s: the close started %v", name, got[started:])
		}
		if note := noteOf(t, env, name, store.KindAsk); !strings.Contains(note, "verify skipped: ") || !strings.Contains(note, "reviewer") {
			t.Errorf("%s: note = %q, want it to say that the reviewer did not run", name, note)
		}
	}
}

// A runner can write where its round's settings are stored, so they are read
// back under the rules they were accepted by.
func TestSettingsARunnerChangedAreCheckedAgain(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := startSent(t, env, "api", testSettings())
	requireStatus(t, resp, body, http.StatusCreated)
	rt, b := env.runtime(t), loadServed(t, env, "api")
	rewrite := func(edit func(*remote.RoundSettings)) relevo.Runtime {
		t.Helper()
		if err := env.srv.storeSettings(rt.Store, "api", 1, testSettings(edit)); err != nil {
			t.Fatal(err)
		}
		return env.srv.roundRuntime(rt, b)
	}

	flagged := rewrite(func(s *remote.RoundSettings) { s.Candidates[0].ExtraArgs = []string{"--dangerously-skip-permissions"} })
	if refs := flagged.Candidates.Refs(); len(refs) != 0 {
		t.Errorf("a round runs with %v after its settings got a permission flag", refs)
	}
	raised := rewrite(func(s *remote.RoundSettings) { s.ActorDef.Tier = "yolo" })
	c, err := raised.Candidates.Resolve(testBuilderToken)
	if err != nil {
		t.Fatal(err)
	}
	if tier := resolve.ResolveTier("", c, raised.Registry, "builder"); tier != harness.TierEdit {
		t.Errorf("tier = %q after the stored one was raised, want the server's highest, edit", tier)
	}
}

// limitRunning ends the round's process the way a usage limit does. The reset is a duration,
// because a clock time that just passed reads as a limit that is over.
func limitRunning(t *testing.T, env *testEnv, name string) {
	t.Helper()
	b := loadServed(t, env, name)
	text := `{"type":"result","subtype":"success","is_error":true,"result":"You've hit your session limit · resets in 2h"}` + "\nrelevo-exit:1\n"
	if err := os.WriteFile(b.Builder.LogPath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	env.runner.finish(b.Builder.PID)
}

func TestServerSwitchesWhileTheMachineIsAway(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := startSent(t, env, "api", testSettings(withReplacement))
	requireStatus(t, resp, body, http.StatusCreated)
	if got := loadServed(t, env, "api").BuilderCandidate; got != testBuilderToken {
		t.Fatalf("round 1 on %q, want the first that was sent", got)
	}

	// From here on nothing is asked of the server: only its own tick runs.
	limitRunning(t, env, "api")
	if err := env.srv.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	b := loadServed(t, env, "api")
	if b.BuilderCandidate != otherToken || b.Builder.PID == 0 {
		t.Fatalf("after the limit the round is on %q (pid %d), want %q running", b.BuilderCandidate, b.Builder.PID, otherToken)
	}
	if specs := startedSpecs(env); len(specs) != 2 || specs[1].Argv[0] != "opencode" {
		t.Errorf("started = %+v, want the second candidate's process", specs)
	}
	note := noteOf(t, env, "api", store.KindSwitch)
	if !strings.Contains(note, "rate-limited") || !strings.Contains(note, otherToken) {
		t.Errorf("switch note = %q, want the limit and the new candidate", note)
	}
}

// A restarted server has only the stored settings: its memory of the round is
// gone, and its own config names another candidate.
func TestARunningRoundKeepsItsSettingsOverARestart(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := startSent(t, env, "api", testSettings(withReplacement, func(s *remote.RoundSettings) { s.TimeoutMS = 60_000 }))
	requireStatus(t, resp, body, http.StatusCreated)

	cfg := env.srv.cfg
	cfg.Candidates, cfg.Registry = nil, nil
	again, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	env.srv = again

	limitRunning(t, env, "api")
	if err := again.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	b := loadServed(t, env, "api")
	if b.BuilderCandidate != otherToken || b.State != store.StateActive {
		t.Fatalf("after the restart the round is %s on %q, want it active on %q", b.State, b.BuilderCandidate, otherToken)
	}
	if b.RoundTimeoutMS != 60_000 {
		t.Errorf("RoundTimeoutMS = %d, want what was sent", b.RoundTimeoutMS)
	}
}

// missingEverything is a server whose harness homes hold none of relevo's agents.
type missingEverything struct{}

func (missingEverything) Missing(kind string, _ []string) []string {
	return []string{"." + kind + "/agents/plan-executor.md"}
}

func TestASentRoundNeedsNoInstalledAgents(t *testing.T) {
	env := setupTestEnv(t, func(cfg *Config) { cfg.Roles = missingEverything{} })
	resp, body := startSent(t, env, "api", testSettings())
	requireStatus(t, resp, body, http.StatusCreated)
	if n := len(startedSpecs(env)); n != 1 {
		t.Errorf("%d processes started, want the round's", n)
	}
}

// Settings beside a running chain's member would change what its rounds run
// with.
func TestNoSettingsAreStoredForARunningChainsMember(t *testing.T) {
	env := setupTestEnv(t)
	bundle := createAndAbsorb(t, env, "api")
	plantOpenCheck(t, env.runtime(t), "shop", "api", 5555)
	form, ct := roundForm(t, 1, "# Plan 1", bundle, testSettings())
	resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/rounds", form, ct)
	if resp.StatusCode < 400 || !strings.Contains(string(body), "belongs to running chain shop") {
		t.Errorf("answer = %d %s, want the chain's refusal", resp.StatusCode, body)
	}
	requireNothingStarted(t, env, "api")
}

func TestAMissingSkillIsToldWithoutAPath(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := startSent(t, env, "api", testSettings(func(s *remote.RoundSettings) { s.ActorDef.Skills = []string{"no-such-skill"} }))
	requireStatus(t, resp, body, http.StatusUnprocessableEntity)
	if !strings.Contains(string(body), "skill no-such-skill is not installed for claude on this host") || strings.Contains(string(body), "SKILL.md") {
		t.Errorf("refusal = %s, want the skill and no path", body)
	}
}

// A round counts against the limit of the actor that was sent, which this
// server's own config need not have.
func TestASentPlannerCountsAsAPlanner(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := startSent(t, env, "api", testSettings(func(s *remote.RoundSettings) {
		s.Actor, s.ActorDef = "thinker", roles.Actor{Agent: "architect"}
	}))
	requireStatus(t, resp, body, http.StatusCreated)
	c, err := env.srv.census()
	if err != nil || c.PlannersRunning != 1 || c.Running != 0 {
		t.Errorf("census = %d planners and %d builders (%v), want one planner", c.PlannersRunning, c.Running, err)
	}
}

// A round that halted never closed, so what ends its binding takes its agent
// files away.
func TestDoneAndUnbindRemoveAHaltedRoundsAgents(t *testing.T) {
	for _, verb := range []string{"done", "unbind"} {
		t.Run(verb, func(t *testing.T) { haltedRoundLosesItsAgents(t, verb) })
	}
}

func haltedRoundLosesItsAgents(t *testing.T, verb string) {
	t.Helper()
	env := setupTestEnv(t)
	resp, body := startSent(t, env, "api", testSettings(bothCandidates, withOwnAgent, func(s *remote.RoundSettings) { s.Candidates = s.Candidates[1:] }))
	requireStatus(t, resp, body, http.StatusCreated)
	agents := filepath.Join(env.runtime(t).Store.Dir("api"), ".agents")
	b := loadServed(t, env, "api")
	b.State, b.Halt, b.Builder.PID = store.StateNeedsYou, "stuck", 0
	if err := env.runtime(t).Store.Save(b); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(agents); err != nil {
		t.Fatalf("a halted round has no agent files: %v", err)
	}
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/"+verb, nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	if _, err := os.Stat(agents); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the agent files outlive their binding: %v", err)
	}
}

// The halt a person reads says why the round has nothing to run on.
func TestAHaltNamesWhyTheSettingsCannotBeUsed(t *testing.T) {
	yolo := func(s *remote.RoundSettings) {
		s.ActorDef.Tier = "yolo"
		s.Candidates = append(s.Candidates, candidate.Candidate{Name: "next", Harness: "codex", Provider: "openai", Model: "m"})
	}
	for name, tc := range map[string]struct {
		change func(t *testing.T, env *testEnv)
		want   string
	}{
		"a lower limit": {func(t *testing.T, env *testEnv) { env.srv.reloaded.Policy.MaxTier = string(harness.TierEdit) }, "tier yolo exceeds max_tier edit"},
		"a damaged file": {func(t *testing.T, env *testEnv) {
			if err := os.WriteFile(settingsPath(env.runtime(t).Store, "api", 1), []byte(`{"actor":`), 0o600); err != nil {
				t.Fatal(err)
			}
			env.srv.settings.drop(env.runtime(t).Store.Dir("api"))
		}, "cannot run with what was sent with it: round settings"},
		"a lost file": {func(t *testing.T, env *testEnv) {
			_ = os.Remove(settingsPath(env.runtime(t).Store, "api", 1))
			env.srv.settings.drop(env.runtime(t).Store.Dir("api"))
		}, errNoSettings.Error()},
		"an unreadable file": {func(t *testing.T, env *testEnv) {
			path := settingsPath(env.runtime(t).Store, "api", 1)
			_ = os.Remove(path)
			if err := os.Symlink(path, path); err != nil {
				t.Fatal(err)
			}
			env.srv.settings.drop(env.runtime(t).Store.Dir("api"))
		}, "sent with it: too many levels of symbolic links"},
	} {
		env := setupTestEnv(t, func(cfg *Config) { cfg.Policy.MaxTier = string(harness.TierYolo) })
		resp, body := startSent(t, env, "api", testSettings(yolo))
		requireStatus(t, resp, body, http.StatusCreated)
		tc.change(t, env)
		limitRunning(t, env, "api")
		if err := env.srv.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		b := loadServed(t, env, "api")
		if b.State != store.StateNeedsYou || !strings.Contains(b.Halt, tc.want) {
			t.Errorf("%s: %s, halt %q, want %q", name, b.State, b.Halt, tc.want)
		}
		if strings.Contains(b.Halt, "configured") || strings.Contains(b.Halt, env.srv.cfg.Root) {
			t.Errorf("%s: halt %q blames the config or names a path of the server", name, b.Halt)
		}
	}
}

// Settings are kept as they came: a limit that was lowered for a while leaves no
// mark on them.
func TestALoweredLimitHoldsOnlyWhileItIsSet(t *testing.T) {
	env := setupTestEnv(t, func(cfg *Config) { cfg.Policy.MaxTier = string(harness.TierYolo) })
	resp, body := startSent(t, env, "api", testSettings(func(s *remote.RoundSettings) {
		s.ActorDef.Tier, s.Candidates[0].Tier = "yolo", "yolo"
	}))
	requireStatus(t, resp, body, http.StatusCreated)
	b := loadServed(t, env, "api")
	for _, limit := range []harness.Tier{harness.TierYolo, harness.TierEdit, harness.TierYolo} {
		s, err := env.srv.loadSettings(env.runtime(t).Store, b, ServerLimits{MaxTier: limit})
		if err != nil || s == nil {
			t.Fatalf("settings = %v, %v", s, err)
		}
		if s.ActorDef.Tier != string(limit) || s.Candidates[0].Tier != string(limit) {
			t.Errorf("under %s: actor at %s, candidate at %s", limit, s.ActorDef.Tier, s.Candidates[0].Tier)
		}
	}
}

func TestACandidateWithoutALoginIsSkipped(t *testing.T) {
	logins := func(cfg *Config) {
		cfg.Accounts = account.Set{{Name: "home", Harness: "claude", Groups: []string{"anthropic"}, Home: "/srv/secret/home"}}
	}
	work := func(s *remote.RoundSettings) { s.Logins = map[string][]string{"claude/anthropic": {"work"}} }

	env := setupTestEnv(t, logins)
	resp, body := startSent(t, env, "api", testSettings(bothCandidates, work))
	requireStatus(t, resp, body, http.StatusCreated)
	if got := decodeView(t, body).Candidate; got != replacementToken {
		t.Errorf("candidate = %q, want the next one", got)
	}
	note := noteOf(t, env, "api", store.KindPick)
	if !strings.Contains(note, "this server has no claude login named work") {
		t.Errorf("pick note = %q, want the reason", note)
	}
	if strings.Contains(note, "home") {
		t.Errorf("pick note = %q names a login the round did not ask for", note)
	}

	alone := setupTestEnv(t, logins)
	resp, body = startSent(t, alone, "api", testSettings(work))
	requireStatus(t, resp, body, http.StatusUnprocessableEntity)
	if strings.Contains(string(body), "/srv/secret") {
		t.Errorf("refusal shows where a login is: %s", body)
	}
	requireNothingStarted(t, alone, "api")

	// With the login it runs on that account.
	has := setupTestEnv(t, logins)
	resp, body = startSent(t, has, "api", testSettings(func(s *remote.RoundSettings) {
		s.Logins = map[string][]string{"claude/anthropic": {"gone", "home"}}
	}))
	requireStatus(t, resp, body, http.StatusCreated)
	if got := loadServed(t, has, "api").BuilderAccount; got != "home" {
		t.Errorf("account = %q, want home", got)
	}
}

func TestATierAboveTheServersIsLowered(t *testing.T) {
	readOnly := func(cfg *Config) { cfg.Policy.MaxTier = string(harness.TierRead) }
	for name, tc := range map[string]struct {
		settings remote.RoundSettings
		fields   []formField
	}{
		"the actor's": {settings: testSettings(func(s *remote.RoundSettings) { s.ActorDef.Tier = "yolo" })},
		"the round's": {settings: testSettings(), fields: optional("tier", "yolo")},
	} {
		env := setupTestEnv(t, readOnly)
		resp, body := startSent(t, env, "api", tc.settings, tc.fields...)
		requireStatus(t, resp, body, http.StatusCreated)
		want := "tier yolo is above this server's highest, so the round runs at read"
		if got := decodeView(t, body).Notice; got != want {
			t.Errorf("%s: notice = %q, want %q", name, got, want)
		}
		if note := noteOf(t, env, "api", store.KindPick); !strings.Contains(note, want) {
			t.Errorf("%s: pick note = %q, want it said there too", name, note)
		}
		argv := startedSpecs(env)[0].Argv
		if i := slices.Index(argv, "--permission-mode"); i < 0 || argv[i+1] != "plan" || slices.Contains(argv, "--dangerously-skip-permissions") {
			t.Errorf("%s: argv = %q, want tier read", name, argv)
		}
	}

	env := setupTestEnv(t, readOnly)
	resp, body := startSent(t, env, "api", testSettings(asReviewer))
	requireStatus(t, resp, body, http.StatusUnprocessableEntity)
	var errBody remote.ErrorBody
	if err := json.Unmarshal(body, &errBody); err != nil || errBody.Code != remote.CodeTierAboveMax {
		t.Errorf("a reader on a read-only server: %s, want %s", body, remote.CodeTierAboveMax)
	}
}

func TestAnOlderMachineIsToldToUpgrade(t *testing.T) {
	env := setupTestEnv(t)
	requireUpgrade := func(what string, resp *http.Response, body []byte) {
		t.Helper()
		requireStatus(t, resp, body, http.StatusUpgradeRequired)
		var errBody remote.ErrorBody
		if err := json.Unmarshal(body, &errBody); err != nil || errBody.Code != remote.CodeVersion || errBody.Message != upgradeSender {
			t.Errorf("%s: %s, want %q", what, body, upgradeSender)
		}
	}

	for _, field := range []string{`"actor":"builder"`, `"candidate":"claude/anthropic/haiku"`, `"gate":"make check"`, `"regate":0`, `"round_timeout_ms":1`} {
		old := `{"name":"old","repo_id":"` + env.repoID + `","base_commit":"` + env.headSHA + `",` + field + `}`
		resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings", []byte(old), "application/json")
		requireUpgrade(field, resp, body)
	}
	for _, path := range []string{"/v1/candidates", "/v1/actors/builder"} {
		resp, body := doSigned(t, env.ts, env.kp, "GET", path, nil, "")
		requireUpgrade(path, resp, body)
	}
	if _, err := env.runtime(t).Store.Load("old"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a refused create was stored: %v", err)
	}

	bundle := createAndAbsorb(t, env, "api")
	form, ct := rawRoundForm(t, 1, "# Plan 1", bundle)
	resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/rounds", form, ct)
	requireUpgrade("a round without settings", resp, body)
	requireNothingStarted(t, env, "api")
}

func TestBadSettingsStoreNothing(t *testing.T) {
	for name, sent := range map[string]string{
		"not JSON":         `{"actor":`,
		"an unknown field": `{"actor":"builder","isolation":"container"}`,
		"no candidate":     `{"actor":"builder","actor_def":{"agent":"builder"},"candidates":[]}`,
		"a path":           `{"actor":"builder","actor_def":{"agent":"builder"},"candidates":[{"name":"a","harness":"claude","provider":"p","model":"m","extra_args":["--log=/home/me/x"]}]}`,
		"an unknown agent": `{"actor":"builder","actor_def":{"agent":"ghost"},"candidates":[{"name":"a","harness":"claude","provider":"p","model":"m"}]}`,
	} {
		env := setupTestEnv(t)
		bundle := createAndAbsorb(t, env, "api")
		form, ct := rawRoundForm(t, 1, "# Plan 1", bundle, formField{"settings", sent})
		resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/rounds", form, ct)
		if resp.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("%s: status = %d (%s), want 422", name, resp.StatusCode, body)
		}
		requireNothingStarted(t, env, "api")
	}
}

func TestABindingKeepsItsActor(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := startSent(t, env, "api", testSettings())
	requireStatus(t, resp, body, http.StatusCreated)
	finishRound(t, env, env.runtime(t), "api", 1)

	form, ct := roundForm(t, 2, "# Plan 2", nil, testSettings(asReviewer))
	resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/rounds", form, ct)
	requireStatus(t, resp, body, http.StatusUnprocessableEntity)
	if !strings.Contains(string(body), relevo.ErrActorChanged.Error()) {
		t.Errorf("refusal = %s", body)
	}
}

func TestAnAllGatedRoundIsRefused(t *testing.T) {
	env := setupTestEnv(t)
	if err := availability.SaveLedger(env.srv.cfg.DB, availability.Ledger{Entries: []availability.Entry{
		{Kind: availability.RateLimited, Subject: "anthropic", At: time.Now(), Source: "relevo"},
	}}); err != nil {
		t.Fatal(err)
	}
	resp, body := startSent(t, env, "api", testSettings())
	requireStatus(t, resp, body, http.StatusUnprocessableEntity)
	if !strings.Contains(string(body), `every candidate serving \"builder\" is gated`) {
		t.Errorf("refusal = %s", body)
	}
	requireNothingStarted(t, env, "api")
}

// A provider only a machine's round names is one its gate may name.
func TestAGateIsHeardForAProviderTheRoundBrought(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := startSent(t, env, "api", testSettings(withReplacement))
	requireStatus(t, resp, body, http.StatusCreated)
	for _, subject := range []string{"opencode/other/m", "other"} {
		sent, _ := json.Marshal(remote.UnavailableRequest{Token: subject, Reason: "limit"})
		resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/unavailable", sent, "application/json")
		requireStatus(t, resp, body, http.StatusOK)
		sent, _ = json.Marshal(remote.AvailableRequest{Subject: subject})
		resp, body = doSigned(t, env.ts, env.kp, "POST", "/v1/available", sent, "application/json")
		requireStatus(t, resp, body, http.StatusOK)
		var cleared remote.AvailableResponse
		if err := json.Unmarshal(body, &cleared); err != nil || cleared.Provider != "other" || cleared.Removed != 1 {
			t.Errorf("clear %s = %s", subject, body)
		}
	}
}

// failingChecks makes a round's check fail and everything else pass.
type failingChecks struct{ *scriptRunner }

func (r failingChecks) ExitCode(ctx context.Context, h spawn.ProcHandle, logPath string) (int, bool) {
	code, ok := r.scriptRunner.ExitCode(ctx, h, logPath)
	if ok && strings.Contains(logPath, "gate") {
		code = 1
	}
	return code, ok
}

func TestTheSentCheckAndRepairsRunOnTheServer(t *testing.T) {
	env := setupTestEnv(t, func(cfg *Config) {
		cfg.Runner = failingChecks{cfg.Runner.(*scriptRunner)}
		cfg.Policy.Gate = &policy.GatePolicy{Regate: new(int)}
		// With none of its own, whatever the repair runs on was sent.
		cfg.Candidates, cfg.Registry = nil, nil
	})
	resp, body := startSent(t, env, "api", testSettings(func(s *remote.RoundSettings) { s.Check, s.Repairs = "false # sent", 1 }))
	requireStatus(t, resp, body, http.StatusCreated)
	b := loadServed(t, env, "api")
	if b.Gate != "false # sent" || b.Regate != 1 {
		t.Fatalf("check = %q with %d repairs, want what was sent", b.Gate, b.Regate)
	}

	rt := env.runtime(t)
	finishGatedRound(t, env, rt, "api", 1)
	if err := env.srv.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	var ran bool
	for _, spec := range startedSpecs(env) {
		ran = ran || strings.Contains(strings.Join(spec.Argv, " "), "false # sent")
	}
	if !ran {
		t.Errorf("the sent check never ran: %+v", startedSpecs(env))
	}
	// The repair opens a round no request came for; it runs with the settings
	// of the round it repairs.
	b = loadServed(t, env, "api")
	if b.Round != 2 || b.Builder.PID == 0 || b.BuilderCandidate != testBuilderToken {
		t.Fatalf("after a failed check: round %d, pid %d on %q (%s %s), want a repair running", b.Round, b.Builder.PID, b.BuilderCandidate, b.State, b.Halt)
	}
	if refs := env.srv.roundRuntime(rt, b).Candidates.Refs(); !slices.Equal(refs, []string{testBuilderToken}) {
		t.Errorf("the repair runs with %v", refs)
	}
}

func TestTheSentScopeIsCheckedOnTheServer(t *testing.T) {
	env := setupTestEnv(t)
	docs := func(s *remote.RoundSettings) {
		s.Actor = "docs"
		s.ActorDef.Scope = &pathscope.Scope{Paths: []string{"@docs"}}
	}
	resp, body := startSent(t, env, "api", testSettings(docs))
	requireStatus(t, resp, body, http.StatusCreated)
	b := loadServed(t, env, "api")
	if err := os.WriteFile(filepath.Join(b.CWD, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	finishRound(t, env, env.runtime(t), "api", 1)
	b = loadServed(t, env, "api")
	if !strings.Contains(b.Halt, "main.go") {
		t.Errorf("state %s, halt %q, want the round halted for main.go", b.State, b.Halt)
	}
}

func TestWhoAmIListsHarnessesAndLoginNames(t *testing.T) {
	env := setupTestEnv(t, func(cfg *Config) {
		cfg.HarnessInstalled = func(kind string) bool { return kind != "codex" }
		cfg.Accounts = account.Set{{Name: "work", Harness: "claude", Groups: []string{"anthropic"}, Home: "/srv/secret/work"}}
	})
	resp, body := doSigned(t, env.ts, env.kp, "GET", "/v1/whoami", nil, "")
	requireStatus(t, resp, body, http.StatusOK)
	var who remote.WhoAmI
	if err := json.Unmarshal(body, &who); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(who.Harnesses, "codex") || !slices.Contains(who.Harnesses, "claude") {
		t.Errorf("harnesses = %v", who.Harnesses)
	}
	if !slices.Equal(who.Logins, []remote.ServerLogin{{Harness: "claude", Name: "work"}}) {
		t.Errorf("logins = %v", who.Logins)
	}
	if strings.Contains(string(body), "/srv/secret") {
		t.Errorf("whoami shows where a login is: %s", body)
	}
}

// withOwnAgent is a round whose writer is an agent file of the machine's own.
func withOwnAgent(s *remote.RoundSettings) {
	s.ActorDef.Agent = "mine"
	s.Agents = map[string]remote.AgentBundle{"mine": {
		Entry: roles.AgentEntry{Shape: "writer", Native: map[string]roles.DefRow{
			"claude":   {Agent: "mine"},
			"opencode": {Agent: "mine"},
		}},
		Files: map[string][]byte{
			"claude":   []byte("---\nname: mine\ndescription: d\n---\nBe the sent one.\n"),
			"opencode": []byte("---\ndescription: d\n---\nBe the sent one.\n"),
		},
	}}
}

func TestTheSentAgentFileRuns(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := startSent(t, env, "api", testSettings(bothCandidates, withOwnAgent), optional("candidate", "haiku-oc")...)
	requireStatus(t, resp, body, http.StatusCreated)
	b := loadServed(t, env, "api")
	dir := env.runtime(t).Store.Dir(b.Name)
	spec := startedSpecs(env)[0]
	file := filepath.Join(dir, ".agents", "001", "opencode", "round-mine.md")
	if want := `OPENCODE_CONFIG_CONTENT={"agent":{"round-mine":{"description":"d","prompt":"{file:` + file + `}"}}}`; !slices.Contains(spec.Env, want) {
		t.Errorf("env = %q, want %q", spec.Env, want)
	}
	if got, err := os.ReadFile(file); err != nil || !strings.Contains(string(got), "Be the sent one.") {
		t.Errorf("agent file = %q (%v)", got, err)
	}
	finishRound(t, env, env.runtime(t), "api", 1)
	if _, err := os.Stat(filepath.Join(dir, ".agents")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the agent files outlive their round: %v", err)
	}

	halted := setupTestEnv(t)
	resp, body = startSent(t, halted, "api", testSettings(withOwnAgent))
	requireStatus(t, resp, body, http.StatusCreated)
	if argv := strings.Join(startedSpecs(halted)[0].Argv, " "); !strings.Contains(argv, "Be the sent one.") {
		t.Errorf("claude argv = %q, want the sent agent in it", argv)
	}
}

// What a server sets for its own opencode may hold the rules it goes by, and a
// round's value would take its place.
func TestASentAgentNeverReplacesTheServersOpencodeConfig(t *testing.T) {
	t.Setenv(harness.OpencodeConfigEnv, `{"permission":"deny"}`)
	env := setupTestEnv(t)
	resp, body := startSent(t, env, "api", testSettings(bothCandidates, withOwnAgent), optional("candidate", "haiku-oc")...)
	requireStatus(t, resp, body, http.StatusUnprocessableEntity)
	if !strings.Contains(string(body), harness.OpencodeConfigEnv) {
		t.Errorf("refusal = %s, want the variable named", body)
	}
	requireNothingStarted(t, env, "api")
}

// Mutation: write with os.WriteFile below filepath.Join(bindingDir, ...) in
// place of the opened root, and the planted links are followed.
func TestAgentBundleCannotWriteOutsideItsDirectory(t *testing.T) {
	for _, name := range []string{"../up", "/etc/passwd", "a/b", "a\\b", "..", ".", "a\x00b", "-x"} {
		for what, edit := range map[string]func(*remote.RoundSettings){
			"agent": func(s *remote.RoundSettings) {
				s.Agents[name] = s.Agents["mine"]
			},
			"definition": func(s *remote.RoundSettings) {
				s.Agents["mine"].Entry.Native["claude"] = roles.DefRow{Agent: name}
			},
			"required agent": func(s *remote.RoundSettings) {
				s.Agents["mine"].Entry.Native["claude"] = roles.DefRow{Agent: "mine", Requires: []string{name}}
			},
			"harness": func(s *remote.RoundSettings) {
				s.Agents["mine"].Files[name] = []byte("x")
			},
		} {
			s := testSettings(withOwnAgent, edit)
			if err := validateRoundSettings(s, ServerLimits{MaxTier: harness.TierEdit}); !errors.Is(err, remote.ErrBadSettings) {
				t.Errorf("%s named %q: err = %v, want it refused", what, name, err)
			}
		}
	}

	// The writer holds on its own, whatever passed the check above.
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, rel := range []string{"../../victim", "/victim", "a/../../../victim"} {
		if err := writeRoundAgents(dir, "001", map[string][]byte{rel: []byte("x")}); err == nil {
			t.Errorf("%q was written", rel)
		}
	}
	// What a runner planted is replaced, never followed.
	for _, link := range []string{".agents", ".agents/001", ".agents/001/opencode"} {
		if err := os.RemoveAll(filepath.Join(dir, ".agents")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(link)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
		if err := writeRoundAgents(dir, "001", map[string][]byte{"opencode/victim": []byte("x"), "victim": []byte("x")}); err != nil {
			t.Errorf("planted %s: %v", link, err)
		}
	}
	left, err := os.ReadDir(outside)
	if err != nil || len(left) != 1 {
		t.Errorf("outside holds %v (%v), want the victim alone", left, err)
	}
	if got, err := os.ReadFile(victim); err != nil || string(got) != "kept" {
		t.Errorf("victim = %q (%v)", got, err)
	}
	if err := writeRoundAgents(filepath.Join(dir, "gone"), "001", nil); err == nil || strings.Contains(err.Error(), dir) {
		t.Errorf("a missing directory: err = %v, want one without its path", err)
	}
}

// A link inside the round's own directory is refused by the call that writes.
func TestWriteNewFollowsNoLink(t *testing.T) {
	outside, dir := t.TempDir(), t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err := os.Symlink(outside, filepath.Join(dir, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "made"), filepath.Join(dir, "file")); err != nil {
		t.Fatal(err)
	}
	// One that stays inside would replace another file of the round.
	inside := filepath.Join(dir, "other")
	if err := os.WriteFile(inside, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", filepath.Join(dir, "inner")); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"sub/x", "file", "inner"} {
		if err := writeNew(root, rel, []byte("x")); err == nil {
			t.Errorf("%s was written through a link", rel)
		}
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Errorf("outside holds %v", left)
	}
	if got, _ := os.ReadFile(inside); string(got) != "kept" {
		t.Errorf("the other file holds %q", got)
	}
}

// The stored file and every answer stay free of the server's own paths.
func TestNoPathOfTheServerIsShown(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := startSent(t, env, "api", testSettings(withOwnAgent))
	requireStatus(t, resp, body, http.StatusCreated)
	rt := env.runtime(t)
	stored, err := rt.Store.ReadFile(settingsPath(rt.Store, "api", 1))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(settingsPath(rt.Store, "api", 1))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("settings file mode = %v (%v), want 0600", info.Mode(), err)
	}
	for what, text := range map[string]string{
		"settings": string(stored), "answer": string(body), "pick": noteOf(t, env, "api", store.KindPick),
	} {
		if strings.Contains(text, env.srv.cfg.Root) {
			t.Errorf("the %s names a path of the server: %s", what, text)
		}
	}
}

func TestAnOversizedCreateIsRefused(t *testing.T) {
	env := setupTestEnv(t)
	body := []byte(`{"name":"` + strings.Repeat("a", maxCreateBytes) + `"}`)
	rec := httptest.NewRecorder()
	env.srv.Handler().ServeHTTP(rec, signedRequest(t, env.kp, "POST", "/v1/bindings", body))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}
