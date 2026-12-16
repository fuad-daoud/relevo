package uplink

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/pathscope"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/store"
)

const (
	twoLoginsJSON = `[
	  {"name":"work","harness":"claude","groups":["anthropic"],"config_dir":"/srv/logins/claude-work"},
	  {"name":"home","harness":"claude","groups":["anthropic"],"config_dir":"/srv/logins/claude-home"},
	  {"name":"zen1","harness":"opencode","groups":["zen"],"integration":"secret-integration","label":"person@example.invalid"},
	  {"name":"unused","harness":"codex","groups":["openai"],"home":"/srv/logins/codex"}
	]`
	ownActorsJSON = `{"builder":{"agent":"mine","tier":"edit","check":true,"placement":["local"],
	  "candidates":["opencode/zen/big",{"candidate":"claude/anthropic/sonnet","off":true},"claude/anthropic/haiku"]}}`
	ownCandidatesJSON = `[
	  {"harness":"claude","provider":"anthropic","model":"haiku","max_concurrency":3},
	  {"harness":"claude","provider":"anthropic","model":"sonnet"},
	  {"harness":"opencode","provider":"zen","model":"big","extra_args":["--variant","max"]},
	  {"harness":"codex","provider":"openai","model":"other-actor"}
	]`
)

// ownAgents is an agents section with the actor's agent, the helper it needs and
// one it does not, with helper as the helper's text.
func ownAgents(helper string) string {
	file := func(body string) string { return base64.StdEncoding.EncodeToString([]byte(body)) }
	return fmt.Sprintf(`{
	  "mine":{"shape":"writer","native":{"claude":{"agent":"mine-native","requires":["helper"]}},"files":{"claude":%q}},
	  "helper":{"shape":"reader","native":{"claude":{"agent":"helper"}},"files":{"claude":%q}},
	  "elsewhere":{"shape":"writer","native":{"claude":{"agent":"elsewhere"}},"files":{"claude":%q}}
	}`, file("---\nname: mine-native\n---\nDo it.\n"), file("---\nname: helper\n---\n"+helper), file("not for this actor"))
}

// configuredRT is remoteBuilderRT's send on a machine with a config of its own:
// an actor with an ordered list, its agents, and more than one login.
func configuredRT(t *testing.T, fr *fakeRemote) (relevo.Runtime, *config.Store) {
	t.Helper()
	rt, st, _ := remoteBuilderRT(t, fr)
	d, err := db.Open(filepath.Join(t.TempDir(), "config"), db.Options{})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	cfg := config.Open(d)
	for _, s := range []struct {
		name config.Section
		body string
	}{
		{config.Candidates, ownCandidatesJSON}, {config.Accounts, twoLoginsJSON},
		{config.Agents, ownAgents("Help.\n")}, {config.Actors, ownActorsJSON},
	} {
		putSection(t, cfg, s.name, s.body)
	}
	rt.Config = cfg
	b, err := st.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	b.BuilderCandidate, b.Tier, b.Gate, b.Regate, b.RoundTimeoutMS = "", "edit", "make check", 2, 90_000
	if err := st.Save(b); err != nil {
		t.Fatal(err)
	}
	return rt, cfg
}

func putSection(t *testing.T, cfg *config.Store, name config.Section, body string) {
	t.Helper()
	if _, err := cfg.As("test", "seed").Put(name, []byte(body)); err != nil {
		t.Fatalf("Put(%s): %v", name, err)
	}
}

// sentSettings reads what the fake server was sent, as a server reads it.
func sentSettings(t *testing.T, fr *fakeRemote) remote.RoundSettings {
	t.Helper()
	s, err := remote.ParseRoundSettings(fr.startRoundSettings)
	if err != nil {
		t.Fatalf("the sent settings do not parse: %v\n%s", err, fr.startRoundSettings)
	}
	return s
}

func sendAPI(t *testing.T, rt relevo.Runtime, o relevo.SendOptions) {
	t.Helper()
	if _, err := relevo.Send(context.Background(), rt, "api", writePlan(t, "# Plan"), o); err != nil {
		t.Fatalf("Send: %v", err)
	}
}

func tokens(s remote.RoundSettings) []string {
	var out []string
	for _, c := range s.Candidates {
		out = append(out, c.Ref().String())
	}
	return out
}

func TestRoundSettingsCarryTheActorsWholeConfig(t *testing.T) {
	t.Parallel()
	fr := &fakeRemote{}
	rt, _ := configuredRT(t, fr)
	sendAPI(t, rt, relevo.SendOptions{})

	s := sentSettings(t, fr)
	if s.Actor != "builder" || s.ActorDef.Agent != "mine" || s.ActorDef.Tier != "edit" || s.Check != "make check" || s.Repairs != 2 {
		t.Errorf("settings = %+v, want the builder actor with its agent, tier, check and repairs", s)
	}
	if s.TimeoutMS != 90_000 {
		t.Errorf("timeout_ms = %d, want the binding's 90000", s.TimeoutMS)
	}
	if want := []string{"opencode/zen/big", "claude/anthropic/haiku"}; !reflect.DeepEqual(tokens(s), want) {
		t.Errorf("candidates = %v, want %v: the actor's order without the one that is off", tokens(s), want)
	}
	if got := s.Candidates[0].ExtraArgs; !reflect.DeepEqual(got, []string{"--variant", "max"}) {
		t.Errorf("extra args = %v, want the candidate complete", got)
	}
	if len(s.Agents) != 2 || len(s.Agents["mine"].Files["claude"]) == 0 || len(s.Agents["helper"].Files["claude"]) == 0 {
		t.Errorf("agents = %v, want the actor's agent and the helper it needs, with their files", s.Agents)
	}
	if s.ActorDef.Placement != nil || s.ActorDef.Candidates != nil {
		t.Errorf("actor = %+v, want neither the placement nor the candidate refs of this machine", s.ActorDef)
	}
}

// A binding without a tier of its own runs at its actor's, which the server
// cannot look up.
func TestTheActorsTierIsSentForABindingWithoutOne(t *testing.T) {
	t.Parallel()
	rt, _ := configuredRT(t, &fakeRemote{})
	b, err := rt.Store.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	b.Tier = ""
	s, err := roundSettings(rt, b, "")
	if err != nil || s.ActorDef.Tier != "edit" {
		t.Errorf("tier = %q (%v), want the actor's, edit", s.ActorDef.Tier, err)
	}
	b.Tier = "read"
	if s, err = roundSettings(rt, b, ""); err != nil || s.ActorDef.Tier != "read" {
		t.Errorf("tier = %q (%v), want the binding's, read", s.ActorDef.Tier, err)
	}
}

// A config without actors still has the built-in ones, made from its candidates.
func TestAConfigWithoutActorsSendsTheBuiltInOne(t *testing.T) {
	t.Parallel()
	rt, _, _ := remoteBuilderRT(t, &fakeRemote{})
	d, err := db.Open(filepath.Join(t.TempDir(), "config"), db.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	rt.Config = config.Open(d)
	putSection(t, rt.Config, config.Candidates, `[{"harness":"claude","provider":"anthropic","model":"haiku","roles":["builder"]}]`)
	b, err := rt.Store.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	s, err := roundSettings(rt, b, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := tokens(s); !reflect.DeepEqual(got, []string{"claude/anthropic/haiku"}) || s.ActorDef.Agent != "plan-executor" {
		t.Errorf("candidates = %v, agent = %q, want the config's candidate with the shipped agent", got, s.ActorDef.Agent)
	}
}

// Within every cap of its own, the whole can still be more than a server reads.
func TestEncodedSettingsOverTheCapAreRefused(t *testing.T) {
	t.Parallel()
	s := remote.RoundSettings{Actor: "builder", ActorDef: roles.Actor{Agent: "plan-executor"}}
	patterns := make([]string, 64)
	for i := range patterns {
		patterns[i] = strings.Repeat("x", 4<<10)
	}
	for i := range 20 {
		s.Candidates = append(s.Candidates, candidate.Candidate{
			Name: fmt.Sprintf("c%d", i), Harness: "claude", Provider: "p", Model: fmt.Sprintf("m%d", i), LimitPatterns: patterns,
		})
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("each part is within its cap: %v", err)
	}
	if _, err := encodeSettings(s); !errors.Is(err, remote.ErrBadSettings) || !strings.Contains(err.Error(), "nothing was sent") {
		t.Errorf("err = %v, want the cap named", err)
	}
}

func TestNamesDirFindsAPathAndNotAPartOfOne(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		text, dir string
		want      bool
	}{
		{"go test ./cmd/app/...", "/app", false},
		{"go build cmd/root", "/root", false},
		{"see ~/app and ./app", "/app", false},
		{"/application", "/app", false},
		{"/app-old /app.go", "/app", false},
		{"cmd/app then /app", "/app", true},
		{"cd /app && make", "/app", true},
		{"Read /app.", "/app", true},
		{"/app", "/app", true},
		{"file:///home/me/x", "/home/me", true},
		{"make -C/home/me/x", "/home/me", true},
		{"LOG=/home/me/log", "/home/me", true},
		{"\"/home/me\"", "/home/me", true},
		{`C:\Users\me\x\check.bat`, `C:\Users\me`, true},
		{"cat /home/me/pro<j/x", "/home/me/pro<j", true},
	} {
		if got := namesDir(tc.text, tc.dir); got != tc.want {
			t.Errorf("namesDir(%q, %q) = %t, want %t", tc.text, tc.dir, got, tc.want)
		}
	}
}

// The settings are searched as they were written, not as JSON escapes them.
func TestOwnPathsAreFoundInEveryField(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{`C:\Users\me`, "/home/me/pro<j"} {
		for where, edit := range map[string]func(*remote.RoundSettings){
			"check":   func(s *remote.RoundSettings) { s.Check = dir + `/check.bat` },
			"scope":   func(s *remote.RoundSettings) { s.ActorDef.Scope = &pathscope.Scope{Paths: []string{dir}} },
			"pattern": func(s *remote.RoundSettings) { s.Candidates = []candidate.Candidate{{LimitPatterns: []string{dir}}} },
			"login":   func(s *remote.RoundSettings) { s.Logins = map[string][]string{dir: nil} },
			"agent": func(s *remote.RoundSettings) {
				s.Agents = map[string]remote.AgentBundle{"a": {Files: map[string][]byte{"claude": []byte(dir)}}}
			},
		} {
			var s remote.RoundSettings
			edit(&s)
			if err := refuseOwnPaths(s, []string{dir}); err == nil || strings.Contains(err.Error(), dir) {
				t.Errorf("%s in the %s: err = %v, want a refusal that does not repeat it", dir, where, err)
			}
		}
	}
	if err := refuseOwnPaths(remote.RoundSettings{Check: "go test ./cmd/app/..."}, []string{"/app"}); err != nil {
		t.Errorf("a package path refused: %v", err)
	}
}

// TestNoLoginIsEverSent pins that a login travels as its name and nothing else:
// not where it is kept, not who it belongs to, and no login the round cannot use.
func TestNoLoginIsEverSent(t *testing.T) {
	t.Parallel()
	fr := &fakeRemote{}
	rt, _ := configuredRT(t, fr)
	sendAPI(t, rt, relevo.SendOptions{})

	want := map[string][]string{"claude/anthropic": {"work", "home"}, "opencode/zen": {"zen1"}}
	if got := sentSettings(t, fr).Logins; !reflect.DeepEqual(got, want) {
		t.Errorf("logins = %v, want the names alone: %v", got, want)
	}
	for _, private := range []string{"/srv/logins", "config_dir", "secret-integration", "example.invalid", "label", "unused", "/fake/repo"} {
		if strings.Contains(string(fr.startRoundSettings), private) {
			t.Errorf("the settings hold %q:\n%s", private, fr.startRoundSettings)
		}
	}
}

// TestAChangedCandidateIsUsedByTheNextRound: the config is read at the send, so
// an edit needs no new binding and no restart.
func TestAChangedCandidateIsUsedByTheNextRound(t *testing.T) {
	t.Parallel()
	fr := &fakeRemote{}
	rt, cfg := configuredRT(t, fr)
	b, err := rt.Store.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	ship := func() remote.RoundSettings {
		t.Helper()
		if _, _, _, err := Ship(context.Background(), rt, b, []byte("# Plan"), "", "", false, nil); err != nil {
			t.Fatalf("Ship: %v", err)
		}
		return sentSettings(t, fr)
	}
	if got := ship().Candidates[1].MaxConcurrency; got != 3 {
		t.Fatalf("max_concurrency = %d, want 3", got)
	}

	putSection(t, cfg, config.Candidates, strings.Replace(ownCandidatesJSON, `"max_concurrency":3`, `"max_concurrency":5`, 1))
	if got := ship().Candidates[1].MaxConcurrency; got != 5 {
		t.Errorf("max_concurrency = %d, want the edited 5", got)
	}
	putSection(t, cfg, config.Actors, strings.Replace(ownActorsJSON, `"opencode/zen/big",`, "", 1))
	if got := tokens(ship()); !reflect.DeepEqual(got, []string{"claude/anthropic/haiku"}) {
		t.Errorf("candidates = %v, want the edited list", got)
	}
}

// TestANamedCandidateGoesFirst: a candidate named for the round, or pinned to the
// binding, is tried first and the rest of the list stays behind it. A named one
// may be one that is off.
func TestANamedCandidateGoesFirst(t *testing.T) {
	t.Parallel()
	fr := &fakeRemote{}
	rt, _ := configuredRT(t, fr)
	b, err := rt.Store.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	pinned := b
	pinned.BuilderPinned, pinned.BuilderCandidate = true, "claude/anthropic/haiku"
	for _, tc := range []struct {
		name, builder string
		b             store.Binding
		want          []string
	}{
		{"named", "claude/anthropic/haiku", b, []string{"claude/anthropic/haiku", "opencode/zen/big"}},
		{"named and off", "claude/anthropic/sonnet", b, []string{"claude/anthropic/sonnet", "opencode/zen/big", "claude/anthropic/haiku"}},
		{"pinned", "", pinned, []string{"claude/anthropic/haiku", "opencode/zen/big"}},
	} {
		s, err := roundSettings(rt, tc.b, tc.builder)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !reflect.DeepEqual(tokens(s), tc.want) {
			t.Errorf("%s: candidates = %v, want %v", tc.name, tokens(s), tc.want)
		}
	}
	if _, err := roundSettings(rt, b, "codex/openai/other-actor"); !errors.Is(err, resolve.ErrRoleNotServed) {
		t.Errorf("a candidate of another actor: err = %v, want ErrRoleNotServed", err)
	}
	b.Role = "gone"
	if _, err := roundSettings(rt, b, ""); !errors.Is(err, resolve.ErrUnknownRole) {
		t.Errorf("an actor this machine no longer has: err = %v, want ErrUnknownRole", err)
	}
}

// TestRefusedSettingsNeverLeaveTheMachine: what the server would refuse, and
// what must not be told to it, stops the send before the server is asked
// anything.
func TestRefusedSettingsNeverLeaveTheMachine(t *testing.T) {
	t.Parallel()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory to look for")
	}
	flagged := strings.Replace(ownCandidatesJSON, `["--variant","max"]`, `["--auto"]`, 1)
	for _, tc := range []struct {
		name       string
		section    config.Section
		body, want string
	}{
		{"a permission flag", config.Candidates, flagged, "permission flag --auto"},
		{"the home directory", config.Agents, ownAgents("Read " + home + "/notes.\n"), "name a directory of this machine"},
		{"the worktree", config.Agents, ownAgents("Read /fake/repo/x.\n"), "name a directory of this machine"},
		{"a key", config.Agents, ownAgents("Use sk-" + strings.Repeat("a", 30) + "\n"), "nothing was sent"},
		{"a file over the cap", config.Agents, ownAgents("" + strings.Repeat("a ", remote.MaxAgentFileBytes/2)), "nothing was sent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fr := &fakeRemote{}
			rt, cfg := configuredRT(t, fr)
			putSection(t, cfg, tc.section, tc.body)
			_, err := relevo.Send(context.Background(), rt, "api", writePlan(t, "# Plan"), relevo.SendOptions{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to say %q", err, tc.want)
			}
			if strings.Contains(err.Error(), home) || strings.Contains(err.Error(), "sk-a") {
				t.Errorf("err = %q repeats what must not be repeated", err)
			}
			if len(fr.calls) != 0 {
				t.Errorf("calls = %v, want none", fr.calls)
			}
		})
	}
}

// TestSendRefusesAServerThatTakesNoSettings: an older server would run the round
// with its own candidates, so it is refused with the side to upgrade named.
func TestSendRefusesAServerThatTakesNoSettings(t *testing.T) {
	t.Parallel()
	fr := &fakeRemote{noRoundSettings: true}
	rt, _ := configuredRT(t, fr)
	_, err := relevo.Send(context.Background(), rt, "api", writePlan(t, "# Plan"), relevo.SendOptions{})
	if err == nil || !strings.Contains(err.Error(), "upgrade relevo on server zen") {
		t.Fatalf("err = %v, want the upgrade refusal", err)
	}
	if got := callsWithPrefix(fr, "StartRound:"); len(got) != 0 {
		t.Errorf("calls = %v, want no round started", got)
	}
}

// TestTheServersNoticeIsRecorded: a tier the server lowered is in its answer, and
// the person reads it in this machine's log.
func TestTheServersNoticeIsRecorded(t *testing.T) {
	t.Parallel()
	fr := &fakeRemote{startRoundResp: remote.BindingView{
		RoundState: remote.RoundRunning, Candidate: "claude/anthropic/haiku", Notice: "tier yolo lowered to edit",
	}}
	rt, _ := configuredRT(t, fr)
	sendAPI(t, rt, relevo.SendOptions{})
	entries, err := rt.Store.ReadLog("api")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Kind == store.KindPick && strings.Contains(e.Note, "tier yolo lowered to edit") {
			return
		}
	}
	t.Errorf("log = %+v, want a pick that says the tier was lowered", entries)
}

// TestALegacyRoleIsSentAsAnActor: a config from before actors names a definition
// per harness. One shipped agent travels as its name; anything else as an agent
// made for the role.
func TestALegacyRoleIsSentAsAnActor(t *testing.T) {
	t.Parallel()
	fr := &fakeRemote{}
	rt, st, _ := remoteBuilderRT(t, fr)
	b, err := st.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	s, err := roundSettings(rt, b, "")
	if err != nil {
		t.Fatal(err)
	}
	if s.ActorDef.Agent != "plan-executor" || len(s.Agents) != 0 {
		t.Errorf("actor = %+v, agents = %v, want the shipped agent by name", s.ActorDef, s.Agents)
	}
	if _, err := encodeSettings(s); err != nil {
		t.Errorf("a server would refuse it: %v", err)
	}

	writer, reader := "writer", "reader"
	for _, tc := range []struct {
		name  string
		row   roles.Row
		shape string
	}{
		{"writer", roles.Row{Shape: &writer, Definitions: map[string]roles.DefRow{"claude": {Agent: "my-own", Requires: []string{"my-helper"}}}}, "writer"},
		{"reader", roles.Row{Shape: &reader, Definitions: map[string]roles.DefRow{"claude": {Agent: "my-own"}}}, "reader"},
	} {
		tc.row.Candidates = []string{testClaudeRef}
		if rt.Registry, err = roles.Build(&roles.File{Rows: map[string]roles.Row{"mine": tc.row}}, rt.Candidates, rt.Policy); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		b.Role = "mine"
		s, err := roundSettings(rt, b, "")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		made := s.Agents["mine"].Entry
		if s.ActorDef.Agent != "mine" || made.Shape != tc.shape || !reflect.DeepEqual(made.Native["claude"], tc.row.Definitions["claude"]) {
			t.Errorf("%s: actor = %+v, agent = %+v, want an agent made from the role's definitions", tc.name, s.ActorDef, made)
		}
	}
}

// TestAnActorWithNothingToRunIsRefused: every candidate off leaves nothing to
// send, and the server would have nothing of its own to add.
func TestAnActorWithNothingToRunIsRefused(t *testing.T) {
	t.Parallel()
	fr := &fakeRemote{}
	rt, cfg := configuredRT(t, fr)
	putSection(t, cfg, config.Actors, `{"builder":{"agent":"mine","candidates":[{"candidate":"claude/anthropic/haiku","off":true}]}}`)
	_, err := relevo.Send(context.Background(), rt, "api", writePlan(t, "# Plan"), relevo.SendOptions{})
	if !errors.Is(err, resolve.ErrRoleNotServed) || len(fr.calls) != 0 {
		t.Errorf("err = %v, calls = %v, want a refusal before the server is asked", err, fr.calls)
	}
}

// TestAnAgentIsFoundByItsDefinitionsName: a definition requires another by the
// name its harness knows, which need not be the config's name for the agent.
func TestAnAgentIsFoundByItsDefinitionsName(t *testing.T) {
	t.Parallel()
	fr := &fakeRemote{}
	rt, cfg := configuredRT(t, fr)
	putSection(t, cfg, config.Agents, strings.Replace(ownAgents("Help.\n"), `"helper":{"shape"`, `"assistant":{"shape"`, 1))
	sendAPI(t, rt, relevo.SendOptions{})
	if got := sentSettings(t, fr).Agents; len(got) != 2 || len(got["assistant"].Files["claude"]) == 0 {
		t.Errorf("agents = %v, want the helper under its own name", got)
	}
}
