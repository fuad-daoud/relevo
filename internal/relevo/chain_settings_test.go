package relevo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// chainConfigCandidates are two candidates of every actor, on two providers, so
// a limit on one leaves the other.
const chainConfigCandidates = `[
  {"harness":"claude","provider":"test","model":"m"},
  {"harness":"claude","provider":"other","model":"m"},
  {"harness":"claude","provider":"late","model":"m"}
]`

// chainConfigActors are the actors a chain can reach, each with list as its
// candidates.
func chainConfigActors(list string) string {
	return fmt.Sprintf(`{
	  "builder":{"agent":"mine","candidates":%[1]s},
	  "reviewer":{"agent":"reviewer","candidates":%[1]s},
	  "lite-planner":{"agent":"architect","candidates":%[1]s},
	  "security":{"agent":"security-reviewer","candidates":%[1]s}
	}`, list)
}

func chainConfigAgent(text string) string {
	file := base64.StdEncoding.EncodeToString([]byte("---\nname: mine\ndescription: d\n---\n" + text + "\n"))
	return fmt.Sprintf(`{"mine":{"shape":"writer","native":{"claude":{"agent":"mine"}},"files":{"claude":%q}}}`, file)
}

const chainConfigList = `["claude/test/m","claude/other/m"]`

func putConfig(t *testing.T, rt Runtime, name config.Section, body string) {
	t.Helper()
	if _, err := rt.Config.As("test", "edit").Put(name, []byte(body)); err != nil {
		t.Fatalf("Put(%s): %v", name, err)
	}
}

// reloadedConfig is the runtime a restarted daemon has: the same store, and the
// config as it is now.
func reloadedConfig(t *testing.T, rt Runtime) Runtime {
	t.Helper()
	l, err := rt.Config.Load()
	if err != nil {
		t.Fatalf("load the config: %v", err)
	}
	rt.Candidates, rt.Policy, rt.Registry, rt.Accounts = l.Candidates, l.Policy, l.Registry, l.Accounts
	rt.ForRound = nil
	return rt
}

// chainConfigRuntime is chainRuntime on a machine with a config of its own.
func chainConfigRuntime(t *testing.T) Runtime {
	t.Helper()
	rt, _ := chainRuntime(t)
	rt.Config = auditStore(t)
	putConfig(t, rt, config.Candidates, chainConfigCandidates)
	putConfig(t, rt, config.Agents, chainConfigAgent("Build it."))
	putConfig(t, rt, config.Actors, chainConfigActors(chainConfigList))
	return reloadedConfig(t, rt)
}

// replaceMachineConfig gives every actor another candidate, deletes the ones a
// chain runs with, and changes the writer's agent.
func replaceMachineConfig(t *testing.T, rt Runtime) Runtime {
	t.Helper()
	putConfig(t, rt, config.Actors, chainConfigActors(`["claude/late/m"]`))
	putConfig(t, rt, config.Candidates, `[{"harness":"claude","provider":"late","model":"m"}]`)
	putConfig(t, rt, config.Agents, chainConfigAgent("Something else."))
	return reloadedConfig(t, rt)
}

// storedRounds is what a chain's row says its rounds run with.
func storedRounds(t *testing.T, rt Runtime, name string) remote.ChainRoundSettings {
	t.Helper()
	rounds, err := ChainRounds(chainStoredRow(t, rt, name))
	if err != nil {
		t.Fatalf("chainRounds: %v", err)
	}
	return rounds
}

// TestWhatAChainsRoundsRunWithIsInItsOwnColumn: the chain's other settings go to the
// other machines, and an agent's text or a login must not go with them.
func TestWhatAChainsRoundsRunWithIsInItsOwnColumn(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	check := func(when string) {
		t.Helper()
		row := chainStoredRow(t, rt, "shop")
		set, err := chainSettingsOf(row)
		if err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal(set)
		if err != nil {
			t.Fatal(err)
		}
		if string(row.SettingsJSON) != string(want) || len(storedRounds(t, rt, "shop")) == 0 {
			t.Errorf("%s: settings = %s with %d bytes of its rounds, want %s and the rounds apart", when, row.SettingsJSON, len(row.RoundSettingsJSON), want)
		}
	}
	haltedConfigChain(t, rt, ChainOptions{})
	check("started")
	if _, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop"}); err != nil {
		t.Fatalf("ChainResume: %v", err)
	}
	check("resumed")
}

// editChainRow changes a stored chain the way another process would.
func editChainRow(t *testing.T, rt Runtime, name string, edit func(*db.ChainRow)) {
	t.Helper()
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		c, err := tx.Chain(name)
		if err != nil {
			return err
		}
		edit(&c)
		return tx.ChainPut(c)
	}); err != nil {
		t.Fatalf("edit chain %s: %v", name, err)
	}
}

// dropStoredRounds makes a chain look as an earlier relevo stored it.
func dropStoredRounds(t *testing.T, rt Runtime, name string) {
	t.Helper()
	editChainRow(t, rt, name, func(c *db.ChainRow) {
		c.RoundSettingsJSON = nil
	})
}

func settingsRefs(s remote.RoundSettings) []string {
	var out []string
	for _, c := range s.Candidates {
		out = append(out, c.Ref().String())
	}
	return out
}

func TestEveryStepsSettingsAreStoredAtTheStart(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	on := true
	startedChain(t, rt, ChainOptions{Security: &on})

	rounds := storedRounds(t, rt, "shop")
	if got, want := slices.Sorted(maps.Keys(rounds)), []string{"builder", "lite-planner", "reviewer", "security"}; !slices.Equal(got, want) {
		t.Fatalf("stored actors = %v, want %v: the steps late in the chain too", got, want)
	}
	for actor, s := range rounds {
		if got := settingsRefs(s); !slices.Equal(got, []string{"claude/test/m", "claude/other/m"}) {
			t.Errorf("%s candidates = %v, want the actor's whole list", actor, got)
		}
	}
	if len(rounds["builder"].Agents["mine"].Files["claude"]) == 0 {
		t.Errorf("builder agents = %v, want the actor's own agent with its file", rounds["builder"].Agents)
	}
}

// walkChainAfterEdit drives a security chain from its first build to its end on
// rt, and returns the candidate each member's rounds started with.
func walkChainAfterEdit(t *testing.T, rt Runtime) map[string]string {
	t.Helper()
	chainBuilderClose(t, rt, "shop", chainDoneBody())
	chainReaderClose(t, rt, "shop-rev", chainVerdictBody("changes"))
	chainReaderClose(t, rt, "shop-plan", chainPlanBody())
	chainBuilderClose(t, rt, "shop", chainDoneBody())
	chainReaderClose(t, rt, "shop-rev", chainVerdictBody("pass"))
	chainReaderClose(t, rt, "shop-sec", chainFindingsBody(0))
	out := map[string]string{}
	for _, name := range []string{"shop", "shop-rev", "shop-plan", "shop-sec"} {
		b := chainBinding(t, rt, name)
		if b.State == store.StateNeedsYou {
			t.Fatalf("%s halted: %s", name, b.Halt)
		}
		out[name] = b.BuilderCandidate
	}
	return out
}

// A daemon started after the edit reads the config new, and the steps that had
// not begun yet are the ones that would show it.
func TestRunningChainIgnoresLaterEdits(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	on := true
	startedChain(t, rt, ChainOptions{Security: &on})
	before := storedRounds(t, rt, "shop")

	rt = replaceMachineConfig(t, rt)
	for name, got := range walkChainAfterEdit(t, rt) {
		if got != "claude/test/m" {
			t.Errorf("%s ran %q, want claude/test/m, which the chain started with", name, got)
		}
	}
	if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusDone) {
		t.Errorf("chain = %s (%s), want done", row.Status, row.Reason)
	}
	after, _ := json.Marshal(storedRounds(t, rt, "shop"))
	if want, _ := json.Marshal(before); string(after) != string(want) {
		t.Error("the chain's settings changed while it ran")
	}
}

// Deleting every actor the chain uses is the strongest edit: nothing about a
// step can come from the config any more.
func TestRunningChainOutlivesItsActors(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	on := true
	startedChain(t, rt, ChainOptions{Security: &on})

	putConfig(t, rt, config.Actors, `{"builder":{"agent":"mine","candidates":["claude/late/m"]}}`)
	rt = reloadedConfig(t, rt)
	walkChainAfterEdit(t, rt)
	if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusDone) {
		t.Errorf("chain = %s (%s), want done", row.Status, row.Reason)
	}
}

// The writer's agent is the one the chain started with, brought with the round
// because the installed one is no longer it.
func TestRunningChainKeepsItsAgent(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	startedChain(t, rt, ChainOptions{})
	rt = replaceMachineConfig(t, rt)

	chainBuilderClose(t, rt, "shop", chainDoneBody())
	chainReaderClose(t, rt, "shop-rev", chainVerdictBody("changes"))
	chainReaderClose(t, rt, "shop-plan", chainPlanBody())

	if round := chainBinding(t, rt, "shop").Round; round != 2 {
		t.Fatalf("builder round = %d, want the correction's 2", round)
	}
	specs := rt.Runner.(*fakeRunner).specs
	found := fmt.Sprint(specs[len(specs)-1])
	if !strings.Contains(found, "Build it.") || strings.Contains(found, "Something else.") {
		t.Errorf("the correction round was started with %s, want the agent the chain started with", found)
	}
}

// The rule that judges a round's changed paths is the one the chain started
// with.
func TestRunningChainKeepsItsScope(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	putConfig(t, rt, config.Actors, strings.Replace(chainConfigActors(chainConfigList), `"agent":"mine"`, `"agent":"mine","scope":{"comments":true}`, 1))
	rt = reloadedConfig(t, rt)
	startedChain(t, rt, ChainOptions{})
	rt = replaceMachineConfig(t, rt)

	if role, ok := rt.RoleRegistry().Role("builder"); !ok || role.Scope != nil {
		t.Fatalf("the edited config still has the scope: %+v", role.Scope)
	}
	role, ok := rt.forRound(chainBinding(t, rt, "shop")).RoleRegistry().Role("builder")
	if !ok || role.Scope == nil || !role.Scope.Comments {
		t.Errorf("scope = %+v, want the comment-only one of the start", role.Scope)
	}
}

// The planner is told the file to write at its start and the chain reads that file
// at its close, so an agent edited between them must not rename it.
func TestRunningChainKeepsItsOutputLabel(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	source := "---\nname: own-planner\ndescription: Plans.\nshape: reader\noutput: design\n---\n\nPlan it.\n"
	putConfig(t, rt, config.Agents, strings.TrimSuffix(chainConfigAgent("Build it."), "}")+fmt.Sprintf(`,"own-planner":{"source":%q}}`, source))
	putConfig(t, rt, config.Actors, strings.Replace(chainConfigActors(chainConfigList), `"agent":"architect"`, `"agent":"own-planner","outputs":{"plan":"artifact"}`, 1))
	rt = reloadedConfig(t, rt)
	startedChain(t, rt, ChainOptions{})
	rt = replaceMachineConfig(t, rt)

	chainBuilderClose(t, rt, "shop", chainDoneBody())
	chainReaderClose(t, rt, "shop-rev", chainVerdictBody("changes"))
	if got := readerOutputLabel(rt, chainBinding(t, rt, "shop-plan")); got != "design" {
		t.Errorf("label = %q, want design, which the chain started with", got)
	}
	chainReaderClose(t, rt, "shop-plan", chainPlanBody())
	editChainRow(t, rt, "shop", func(c *db.ChainRow) { c.Status = string(chain.StatusDone) })
	if got := readerOutputLabel(rt, chainBinding(t, rt, "shop-plan")); got != "design" {
		t.Errorf("label after the end = %q, want design, the name of the files written", got)
	}
}

// A limit in the middle of a chain takes the next candidate of the chain's own
// list, not of the machine's current one.
func TestLimitInARunningChainMovesOnInItsOwnList(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	startedChain(t, rt, ChainOptions{})
	rt = replaceMachineConfig(t, rt)

	b := chainBinding(t, rt, "shop")
	own := rt.forRound(b)
	if _, err := availability.Unavailable(AvailabilityDeps(own), "claude/test/m", time.Time{}, "5h window"); err != nil {
		t.Fatalf("Unavailable: %v", err)
	}
	next, err := reconcile(t, own, b)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if next.BuilderCandidate != "claude/other/m" {
		t.Errorf("switched to %q (%s), want claude/other/m, the chain's second", next.BuilderCandidate, next.Halt)
	}
}

// A chain an earlier relevo stored has no settings of its own. On this machine
// it goes on with this machine's config, as it did when it was started, and a
// resume gives it settings.
func TestChainStoredWithoutSettingsRunsWithTheMachinesConfig(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	startedChain(t, rt, ChainOptions{})
	dropStoredRounds(t, rt, "shop")
	if rounds := storedRounds(t, rt, "shop"); rounds != nil {
		t.Fatalf("rounds = %v, want none", rounds)
	}

	rt = replaceMachineConfig(t, rt)
	chainBuilderClose(t, rt, "shop", chainDoneBody())
	if got := chainBinding(t, rt, "shop-rev").BuilderCandidate; got != "claude/late/m" {
		t.Errorf("reviewer ran %q, want claude/late/m of the current config", got)
	}
}

// Settings that do not read stop the member; they never fall back to the
// machine's own candidates.
func TestUnreadableChainSettingsStopTheMember(t *testing.T) {
	t.Parallel()
	for what, body := range map[string]string{
		"a newer relevo's member": `{"builder":{"actor":"builder","invented":1}}`,
		"no candidate":            `{"builder":{"actor":"builder"}}`,
		"another actor only":      "",
	} {
		rt := chainConfigRuntime(t)
		startedChain(t, rt, ChainOptions{})
		rounds := storedRounds(t, rt, "shop")
		delete(rounds, "builder")
		editChainRow(t, rt, "shop", func(c *db.ChainRow) {
			c.RoundSettingsJSON = []byte(body)
			if body == "" {
				var err error
				if c.RoundSettingsJSON, err = json.Marshal(rounds); err != nil {
					t.Fatal(err)
				}
			}
		})
		b := chainBinding(t, rt, "shop")
		own := rt.forRound(b)
		_, err := resolve.ResolveRole(own.RoleRegistry(), own.Candidates, nil, "", "builder")
		if err == nil || !strings.Contains(err.Error(), "resume it to give it the current ones") {
			t.Errorf("%s: pick err = %v, want one that says to resume the chain", what, err)
		}
		s, err := BuildRoundSettings(rt, b, "")
		if err == nil {
			_, err = EncodeRoundSettings(s)
		}
		if err == nil {
			t.Errorf("%s: settings were made for a server, want an error", what)
		}
	}
}

func TestPinnedLoginsAreTheNamedOnesAlone(t *testing.T) {
	t.Parallel()
	have := account.Set{
		{Name: "work", Harness: account.Claude, Groups: []string{"test"}, ConfigDir: "/w"},
		{Name: "new", Harness: account.Claude, Groups: []string{"test"}, ConfigDir: "/n"},
		{Name: "later", Harness: account.Claude, Groups: []string{"other"}, ConfigDir: "/l"},
	}
	s := remote.RoundSettings{
		Candidates: []candidate.Candidate{{Harness: "claude", Provider: "test", Model: "m"}, {Harness: "claude", Provider: "other", Model: "m"}},
		Logins:     map[string][]string{remote.LoginPool("claude", "test"): {"work"}},
	}
	var got []string
	for _, a := range pinnedLogins(s, have) {
		got = append(got, a.Name)
	}
	if !slices.Equal(got, []string{"work"}) {
		t.Errorf("logins = %v, want the named one: the others were added later", got)
	}
}

// A login the chain started with and that is gone makes its candidates unable to
// run; running them under another login is never the answer.
func TestLocalCannotRunNamesWhatIsGone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	rt := chainConfigRuntime(t)
	cfg, err := loadRoundConfig(rt)
	if err != nil {
		t.Fatal(err)
	}
	s, err := cfg.settings(store.Binding{}, "")
	if err != nil {
		t.Fatal(err)
	}
	c := s.Candidates[0]
	if why := localCannotRun(nil, s, c); why != "" {
		t.Errorf("cannot run: %s, want it to bring its agent", why)
	}
	s.Logins = map[string][]string{remote.LoginPool("claude", "test"): {"work"}}
	if why := localCannotRun(nil, s, c); !strings.Contains(why, "claude login work") {
		t.Errorf("why = %q, want the login that is gone", why)
	}
	s.Logins = nil
	s.ActorDef.Agent = "nowhere"
	if why := localCannotRun(nil, s, c); why == "" {
		t.Error("an actor without its agent can run, want why not")
	}
	if why := localCannotRun(nil, remote.RoundSettings{}, c); why == "" {
		t.Error("settings without candidates can run, want why not")
	}
}

// While the installed agent is the one the settings hold, the round runs it; a
// harness takes more from an installed agent than from one that comes with a
// round.
func TestAgentsAreBroughtOnlyWhenTheInstalledOnesDiffer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	rt := chainConfigRuntime(t)
	cfg, err := loadRoundConfig(rt)
	if err != nil {
		t.Fatal(err)
	}
	s, err := cfg.settings(store.Binding{}, "")
	if err != nil {
		t.Fatal(err)
	}
	role := harness.RoleSpec{Definition: "mine", Definitions: []string{"mine"}}
	accountHome := t.TempDir()
	for what, tc := range map[string]struct {
		home string
		path func(kind, name string) (string, bool)
		root string
	}{
		"the harness's home": {"", harness.DefinitionPath, home},
		"an account's home":  {accountHome, harness.AccountDefinitionPath, accountHome},
	} {
		if changed, err := agentsChanged(s, tc.home, "claude", role); err != nil || !changed {
			t.Errorf("%s: changed = %t, %v, want true while none is installed", what, changed, err)
		}
		rel, ok := tc.path("claude", "mine")
		if !ok {
			t.Fatal("claude has no place for an agent")
		}
		full := filepath.Join(tc.root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, s.Agents["mine"].Files["claude"], 0o644); err != nil {
			t.Fatal(err)
		}
		if changed, err := agentsChanged(s, tc.home, "claude", role); err != nil || changed {
			t.Errorf("%s: changed = %t, %v, want false for the same file", what, changed, err)
		}
		if err := os.WriteFile(full, []byte("edited"), 0o644); err != nil {
			t.Fatal(err)
		}
		if changed, err := agentsChanged(s, tc.home, "claude", role); err != nil || !changed {
			t.Errorf("%s: changed = %t, %v, want true for an edited file", what, changed, err)
		}
	}
	if _, err := installedAgent("", "nothing", "mine"); err == nil {
		t.Error("an unknown harness has an installed agent")
	}
}

func TestLoginAgentHomeIsTheCandidatesAccount(t *testing.T) {
	t.Parallel()
	dir, second := t.TempDir(), t.TempDir()
	set := account.Set{
		{Name: "work", Harness: account.Claude, Groups: []string{"test"}, ConfigDir: dir},
		{Name: "home", Harness: account.Claude, Groups: []string{"test"}, ConfigDir: second},
	}
	for _, tc := range []struct{ ref, login, want string }{
		{"claude/test/m", "", dir},
		{"claude/test/m", "home", second},
		{"claude/test/m", "gone", dir},
		{"", "home", ""},
		{"claude/other/m", "home", ""},
	} {
		if got := loginAgentHome(set, store.Binding{BuilderCandidate: tc.ref, BuilderAccount: tc.login}); got != tc.want {
			t.Errorf("home of %q on login %q = %q, want %q", tc.ref, tc.login, got, tc.want)
		}
	}
}

// missingAll says every definition is missing, and which ones it was asked for.
type missingAll struct{ asked *[]string }

func (m missingAll) Missing(_ string, definitions []string) []string {
	*m.asked = append(*m.asked, definitions...)
	return definitions
}

type missingAllIn struct{ missingAll }

func (m missingAllIn) MissingIn(_, kind string, definitions []string) []string {
	return m.Missing(kind, definitions)
}

// What the settings bring is not asked for among the installed definitions.
func TestBroughtRolesAreNotMissing(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	cfg, err := loadRoundConfig(rt)
	if err != nil {
		t.Fatal(err)
	}
	s, err := cfg.settings(store.Binding{}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, installed := range []harness.RoleChecker{missingAll{new([]string)}, missingAllIn{missingAll{new([]string)}}} {
		roles := broughtRoles{installed: installed, settings: s}
		if got := roles.Missing("claude", []string{"mine", "reviewer"}); !slices.Equal(got, []string{"reviewer"}) {
			t.Errorf("missing = %v, want the shipped one alone", got)
		}
		if got := roles.MissingIn("/home", "claude", []string{"mine", "reviewer"}); !slices.Equal(got, []string{"reviewer"}) {
			t.Errorf("missing in a home = %v, want the shipped one alone", got)
		}
	}
	s.Agents = map[string]remote.AgentBundle{"mine": {}}
	s.Agents["mine"] = remote.AgentBundle{Entry: s.Agents["mine"].Entry}
	entry := s.Agents["mine"]
	entry.Entry.Source = "not an agent"
	s.Agents["mine"] = entry
	if got := (broughtRoles{installed: missingAll{new([]string)}, settings: s}).Missing("claude", []string{"mine"}); !slices.Equal(got, []string{"mine"}) {
		t.Errorf("missing = %v, want an agent that does not read to count as not brought", got)
	}
}

// A pin is tried first for its actor, and a name the actor does not run is
// refused with a bind's words.
func TestBuildChainRoundsPutsANamedCandidateFirst(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	def, err := workflow.WithParams(workflow.Default(), map[string]string{"reviewer": "reviewer", "planner": "lite-planner"})
	if err != nil {
		t.Fatal(err)
	}
	rounds, err := buildChainRounds(rt, def, map[string]string{"builder": "claude/other/m"}, map[string]string{"reviewer": "claude/other/m", "lite-planner": "claude/gone/m"})
	if err != nil {
		t.Fatalf("buildChainRounds: %v", err)
	}
	for actor, want := range map[string]string{"builder": "claude/other/m", "reviewer": "claude/other/m", "lite-planner": "claude/test/m"} {
		if got := settingsRefs(rounds[actor]); got[0] != want || len(got) != 2 {
			t.Errorf("%s candidates = %v, want %s first of both", actor, got, want)
		}
	}
	_, err = buildChainRounds(rt, def, map[string]string{"builder": "claude/late/m"}, nil)
	if !errors.Is(err, resolve.ErrRoleNotServed) || !strings.Contains(err.Error(), `does not serve actor "builder"`) {
		t.Errorf("err = %v, want bind's refusal", err)
	}
}

// What a server would refuse, and this machine's directories, never leave it.
func TestCheckRoundsToSend(t *testing.T) {
	t.Parallel()
	good := func() remote.ChainRoundSettings {
		rt := chainConfigRuntime(t)
		def, err := workflow.WithParams(workflow.Default(), map[string]string{"reviewer": "reviewer", "planner": "lite-planner"})
		if err != nil {
			t.Fatal(err)
		}
		rounds, err := buildChainRounds(rt, def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return rounds
	}
	if err := checkRoundsToSend(good(), "/repo/shop"); err != nil {
		t.Fatalf("good settings refused: %v", err)
	}
	for what, tc := range map[string]struct {
		edit func(remote.ChainRoundSettings)
		want string
	}{
		"nothing": {func(r remote.ChainRoundSettings) { clear(r) }, "nothing was sent"},
		"a directory": {func(r remote.ChainRoundSettings) {
			s := r["reviewer"]
			s.Agents = map[string]remote.AgentBundle{"mine": {Entry: r["builder"].Agents["mine"].Entry, Files: map[string][]byte{"claude": []byte("---\nname: mine\ndescription: d\n---\nsee /repo/shop/x\n")}}}
			r["reviewer"] = s
			b := r["builder"]
			b.Agents = s.Agents
			r["builder"] = b
		}, "a directory of this machine"},
		"too much": {func(r remote.ChainRoundSettings) {
			for i := range 11 {
				s := r["builder"]
				s.Actor = fmt.Sprintf("a%d", i)
				s.Agents = maps.Clone(s.Agents)
				for j := range 3 {
					name := fmt.Sprintf("big%d-%d", i, j)
					s.Agents[name] = remote.AgentBundle{
						Entry: roles.AgentEntry{Shape: "reader", Native: map[string]roles.DefRow{"claude": {Agent: name}}},
						Files: map[string][]byte{"claude": []byte("---\nname: " + name + "\ndescription: d\n---\n" + strings.Repeat("x", 250<<10))},
					}
				}
				r[s.Actor] = s
			}
		}, "over the"},
	} {
		rounds := good()
		tc.edit(rounds)
		if err := checkRoundsToSend(rounds, "/repo/shop"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", what, err, tc.want)
		}
	}
}

func TestCheckRoundsCoverNamesTheActor(t *testing.T) {
	t.Parallel()
	def, err := workflow.WithParams(workflow.Default(), map[string]string{"reviewer": "reviewer", "planner": "lite-planner", "scan": "false"})
	if err != nil {
		t.Fatal(err)
	}
	rounds := remote.ChainRoundSettings{}
	for _, actor := range workflow.UsedActors(def) {
		rounds[actor] = remote.RoundSettings{Actor: actor}
	}
	if err := checkRoundsCover(def, rounds); err != nil {
		t.Errorf("exact settings refused: %v", err)
	}
	rounds["designer"] = remote.RoundSettings{Actor: "designer"}
	if err := checkRoundsCover(def, rounds); err == nil || !strings.Contains(err.Error(), "designer") {
		t.Errorf("one too many: err = %v, want it named", err)
	}
	delete(rounds, "designer")
	delete(rounds, "lite-planner")
	if err := checkRoundsCover(def, rounds); err == nil || !strings.Contains(err.Error(), "lite-planner") {
		t.Errorf("one missing: err = %v, want it named", err)
	}
}

// A halted chain's member keeps to the chain's settings only for what belongs to
// the chain: what a person sends it meanwhile is a round of its own.
func TestChainRuntimeFollowsTheChainsStatus(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	startedChain(t, rt, ChainOptions{})
	b := chainBinding(t, rt, "shop")
	editChainRow(t, rt, "shop", func(c *db.ChainRow) { c.Status = string(chain.StatusHalted) })
	if _, ok := ChainRuntime(rt, b, true); ok {
		t.Error("a halted chain's member is narrowed as if its chain ran")
	}
	if _, ok := ChainRuntime(rt, b, false); !ok {
		t.Error("a halted chain's member has no settings, want the chain's")
	}
	if _, ok := ChainRuntime(rt, store.Binding{Name: "other"}, false); ok {
		t.Error("a binding of no chain has settings")
	}
	if _, ok := ChainRuntime(Runtime{}, b, false); ok {
		t.Error("a runtime without a store has settings")
	}
	editChainRow(t, rt, "shop", func(c *db.ChainRow) { c.Server = "zen" })
	if _, ok := ChainRuntime(rt, b, false); ok {
		t.Error("a chain its server runs has settings here")
	}
}

// What a server is sent for a running chain's writer is what the chain started
// with, with the check of the round.
func TestRemoteWriterOfARunningChainSendsTheChainsSettings(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	startedChain(t, rt, ChainOptions{})
	rt = replaceMachineConfig(t, rt)
	b := chainBinding(t, rt, "shop")
	b.Gate, b.Regate, b.RoundTimeoutMS = "make check", 2, 60_000

	s, err := BuildRoundSettings(rt, b, "")
	if err != nil {
		t.Fatalf("BuildRoundSettings: %v", err)
	}
	if got := settingsRefs(s); !slices.Equal(got, []string{"claude/test/m", "claude/other/m"}) || s.Check != "make check" || s.Repairs != 2 || s.TimeoutMS != 60_000 {
		t.Errorf("settings = %v %q %d %d, want the chain's candidates and the round's check", got, s.Check, s.Repairs, s.TimeoutMS)
	}
	editChainRow(t, rt, "shop", func(c *db.ChainRow) { c.Status = string(chain.StatusStopped) })
	if s, err = BuildRoundSettings(rt, b, ""); err != nil || !slices.Equal(settingsRefs(s), []string{"claude/late/m"}) {
		t.Errorf("a stopped chain's member sends %v, %v, want the machine's current config", settingsRefs(s), err)
	}
}
