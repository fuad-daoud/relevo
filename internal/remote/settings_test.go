package remote

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/pathscope"
	"github.com/fuad-daoud/relevo/internal/roles"
)

func TestRoundSettingsValidate(t *testing.T) {
	t.Parallel()
	if err := filledRoundSettings().Validate(); err != nil {
		t.Fatalf("good settings refused: %v", err)
	}
	long := strings.Repeat("x", maxItemBytes+1)
	many := make([]string, maxListItems+1)
	key := "sk-" + strings.Repeat("a1", 12)
	native := func(body string) map[string]AgentBundle {
		return map[string]AgentBundle{"mine": {
			Entry: roles.AgentEntry{Shape: "writer", Native: map[string]roles.DefRow{"claude": {Agent: "mine"}}},
			Files: map[string][]byte{"claude": []byte(body)},
		}}
	}
	for _, tc := range []struct {
		name string
		edit func(*RoundSettings)
		want string
	}{
		{"no actor", func(s *RoundSettings) { s.Actor = "" }, "actor is required"},
		{"actor path", func(s *RoundSettings) { s.Actor = "../up" }, ""},
		{"placement", func(s *RoundSettings) { s.ActorDef.Placement = []string{"zen"} }, "placement"},
		{"second list", func(s *RoundSettings) { s.ActorDef.Candidates = []roles.Entry{{Candidate: "x"}} }, "belong in candidates"},
		{"many skills", func(s *RoundSettings) { s.ActorDef.Skills = many }, "too many"},
		{"long scope", func(s *RoundSettings) { s.ActorDef.Scope = &pathscope.Scope{Paths: []string{long}} }, "too long"},
		{"bad tier", func(s *RoundSettings) { s.ActorDef.Tier = "root" }, ""},
		{"unknown agent", func(s *RoundSettings) { s.ActorDef.Agent = "ghost" }, "ghost"},

		{"no candidates", func(s *RoundSettings) { s.Candidates = nil }, "no candidates"},
		{"many candidates", func(s *RoundSettings) { s.Candidates = make([]candidate.Candidate, maxCandidates+1) }, "over the cap"},
		{"same candidate twice", func(s *RoundSettings) { s.Candidates = append(s.Candidates, s.Candidates[0]) }, ""},
		{"unnamed", func(s *RoundSettings) { s.Candidates[0].Name = "a/b" }, "no valid name"},
		{"unknown harness", func(s *RoundSettings) { s.Candidates[0].Harness = "sh" }, "unknown harness"},
		{"provider", func(s *RoundSettings) { s.Candidates[0].Provider = "a b" }, "plain name"},
		{"model is a flag", func(s *RoundSettings) { s.Candidates[0].Model = "--yolo" }, "plain name"},
		{"tree", func(s *RoundSettings) { s.Candidates[0].Tree = "/x" }, "sending machine's own"},
		{"roles", func(s *RoundSettings) { s.Candidates[0].Roles = []string{"builder"} }, "sending machine's own"},
		{"long argument", func(s *RoundSettings) { s.Candidates[0].ExtraArgs = []string{long} }, "too long"},
		{"many windows", func(s *RoundSettings) {
			s.Candidates[0].Windows = &candidate.Windows{Only: make([]candidate.Window, maxListItems+1)}
		}, "windows"},
		{"permission flag", func(s *RoundSettings) { s.Candidates[0].ExtraArgs = []string{"--permission-mode=plan"} }, "permission flag"},
		{"secret argument", func(s *RoundSettings) { s.Candidates[0].ExtraArgs = []string{"--api-key", "x"} }, "key or token"},
		{"secret value", func(s *RoundSettings) { s.Candidates[0].ExtraArgs = []string{"--x=" + key} }, "key or token"},
		{"own path", func(s *RoundSettings) { s.Candidates[0].ExtraArgs = []string{"--log", "/home/me/log"} }, "path on the sending"},
		{"own path in a url", func(s *RoundSettings) { s.Candidates[0].ExtraArgs = []string{"--log=file:///home/me/log"} }, "path on the sending"},
		{"tilde", func(s *RoundSettings) { s.Candidates[0].ExtraArgs = []string{"--log=~/log"} }, "path on the sending"},

		{"login pool", func(s *RoundSettings) { s.Logins = map[string][]string{"codex/openai": {"work"}} }, "no candidate uses"},
		{"no login names", func(s *RoundSettings) { s.Logins["claude/anthropic"] = nil }, "want 1 to"},
		{"login path", func(s *RoundSettings) { s.Logins["claude/anthropic"] = []string{"../x"} }, "not an account name"},

		{"many agents", func(s *RoundSettings) {
			for i := range maxAgents + 1 {
				s.Agents[string(rune('a'+i%26))+strings.Repeat("a", i/26)] = AgentBundle{}
			}
		}, "over the cap"},
		{"agent name is a path", func(s *RoundSettings) { s.Agents["../up"] = s.Agents["mine"] }, ""},
		{"definition is a path", func(s *RoundSettings) {
			s.Agents["mine"].Entry.Native["claude"] = roles.DefRow{Agent: "../up"}
		}, ""},
		{"large source", func(s *RoundSettings) {
			s.Agents = map[string]AgentBundle{"mine": {Entry: roles.AgentEntry{Source: strings.Repeat("x", MaxAgentFileBytes+1)}}}
		}, "source is over"},
		{"secret source", func(s *RoundSettings) {
			s.Agents = map[string]AgentBundle{"mine": {Entry: roles.AgentEntry{Source: key}}}
		}, "source holds a key"},
		{"unnamed harness", func(s *RoundSettings) { s.Agents["mine"].Files["codex"] = nil }, "does not name"},
		{"large file", func(s *RoundSettings) { s.Agents = native(strings.Repeat("x", MaxAgentFileBytes+1)) }, "too large"},
		{"binary file", func(s *RoundSettings) { s.Agents = native("a\x00b") }, "not text"},
		{"secret scope", func(s *RoundSettings) { s.ActorDef.Scope = &pathscope.Scope{Paths: []string{key}} }, "a key or token is in"},
		{"secret pattern", func(s *RoundSettings) { s.Candidates[0].LimitPatterns = []string{key} }, "a key or token is in"},
		{"secret file", func(s *RoundSettings) { s.Agents = native(key) }, "holds a key"},
		{"all files too large", func(s *RoundSettings) {
			for i := range 9 {
				s.Agents["a"+string(rune('a'+i))] = native(strings.Repeat("x", MaxAgentFileBytes))["mine"]
			}
		}, "the agents are"},

		{"long check", func(s *RoundSettings) { s.Check = strings.Repeat("x", maxCheckBytes+1) }, "check is too long"},
		{"secret check", func(s *RoundSettings) { s.Check = "TOKEN=" + key + " make" }, "check holds a key"},
		{"timeout", func(s *RoundSettings) { s.TimeoutMS = -1 }, "timeout_ms"},
		{"long timeout", func(s *RoundSettings) { s.TimeoutMS = maxTimeoutMS + 1 }, "timeout_ms"},
		{"repairs", func(s *RoundSettings) { s.Repairs = maxRepairs + 1 }, "repairs"},
		{"reader with a check", func(s *RoundSettings) {
			s.Actor, s.ActorDef, s.Agents = "reviewer", roles.Actor{Agent: "reviewer"}, nil
		}, "reader round has no check"},
	} {
		s := filledRoundSettings()
		tc.edit(&s)
		err := s.Validate()
		if !errors.Is(err, ErrBadSettings) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one naming %q", tc.name, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), key) {
			t.Errorf("%s: the refusal repeats the secret", tc.name)
		}
	}
}

// A limit counted in tokens is no token.
func TestPrivateArgKnowsALimitFromASecret(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--max-thinking-tokens", "4000"}, {"--max-tokens=1"}, {"--effort", "high"}} {
		if why := privateArg(args); why != "" {
			t.Errorf("%q refused: %s", args, why)
		}
	}
	for _, args := range [][]string{{"--token", "x"}, {"--auth-token=x"}, {"--api-keys", "x"}, {"--credentials=x"}, {"--PASSWORD", "x"}} {
		if privateArg(args) == "" {
			t.Errorf("%q was taken", args)
		}
	}
	s := filledRoundSettings()
	s.Candidates[0].ExtraArgs = []string{"--max-thinking-tokens", "4000"}
	if err := s.Validate(); err != nil {
		t.Errorf("a thinking budget refused: %v", err)
	}
}

func TestParseRoundSettingsIsStrict(t *testing.T) {
	t.Parallel()
	good, err := json.Marshal(filledRoundSettings())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseRoundSettings(good); err != nil {
		t.Fatalf("good settings refused: %v", err)
	}
	for name, body := range map[string]string{
		"unknown field":        `{"actor":"builder","isolation":"none"}`,
		"unknown nested field": `{"actor":"builder","candidates":[{"harness":"claude","login":"x"}]}`,
		"data after":           string(good) + "{}",
		"not an object":        `[]`,
		"too large":            `"` + strings.Repeat("x", MaxRoundSettingsBytes) + `"`,
	} {
		_, err := ParseRoundSettings([]byte(body))
		if !errors.Is(err, ErrBadSettings) {
			t.Errorf("%s: err = %v, want ErrBadSettings", name, err)
			continue
		}
		if unknown := strings.HasPrefix(name, "unknown"); strings.Contains(err.Error(), "upgrade relevo on the server") != unknown {
			t.Errorf("%s: err = %v, want it to say what to upgrade: %t", name, err, unknown)
		}
	}
}

// Mutation: let agentDoc fall through to the shipped copy first and the sent
// file of a shipped name is lost.
func TestAgentDocsComeFromTheRound(t *testing.T) {
	t.Parallel()
	source := "---\nname: helper\nshape: reader\ndescription: helps\noutput: notes\n---\nHelp.\n"
	s := RoundSettings{Agents: map[string]AgentBundle{
		"mine": {
			Entry: roles.AgentEntry{Shape: "writer", Native: map[string]roles.DefRow{"claude": {Agent: "plan-executor"}}},
			Files: map[string][]byte{"claude": []byte("mine")},
		},
		"helper": {Entry: roles.AgentEntry{Source: source}},
		"broken": {Entry: roles.AgentEntry{Source: "---\nnope"}},
	}}
	docs, err := s.AgentDocs("claude", harness.RoleSpec{Definition: "plan-executor", Definitions: []string{"plan-executor", "helper", "researcher", "ghost"}})
	if err != nil {
		t.Fatal(err)
	}
	if string(docs["plan-executor"]) != "mine" {
		t.Errorf("plan-executor = %q, want the sent file", docs["plan-executor"])
	}
	if !strings.Contains(string(docs["helper"]), "Help.") {
		t.Errorf("helper = %q, want it rendered from its source", docs["helper"])
	}
	shipped, _ := harness.AgentDoc("researcher", "claude")
	if string(docs["researcher"]) != string(shipped) {
		t.Error("researcher is not the shipped definition")
	}
	if _, ok := docs["ghost"]; ok {
		t.Error("an agent nobody has got a definition")
	}
	// Two agents naming one definition: the first by name, at every start.
	s.Agents["nine"] = AgentBundle{
		Entry: roles.AgentEntry{Shape: "writer", Native: map[string]roles.DefRow{"claude": {Agent: "plan-executor"}}},
		Files: map[string][]byte{"claude": []byte("nine")},
	}
	for range 20 {
		docs, err := s.AgentDocs("claude", harness.RoleSpec{Definition: "plan-executor"})
		if err != nil || string(docs["plan-executor"]) != "mine" {
			t.Fatalf("plan-executor = %q (%v), want mine every time", docs["plan-executor"], err)
		}
	}
	if _, err := s.AgentDocs("claude", harness.RoleSpec{Definition: "broken"}); err == nil {
		t.Error("a source that does not parse gave no error")
	}
}
