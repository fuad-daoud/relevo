package remote

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/roles"
)

// chainSettingsFixture is a writer and a reader that share a candidate.
func chainSettingsFixture() ChainRoundSettings {
	opus := candidate.Candidate{Name: "opus", Harness: "claude", Provider: "anthropic", Model: "opus"}
	gpt := candidate.Candidate{Name: "gpt", Harness: "codex", Provider: "openai", Model: "gpt"}
	logins := map[string][]string{"claude/anthropic": {"work"}}
	return ChainRoundSettings{
		"builder":  {Actor: "builder", ActorDef: roles.Actor{Agent: "plan-executor", Tier: "edit"}, Candidates: []candidate.Candidate{gpt, opus}, Logins: logins},
		"reviewer": {Actor: "reviewer", ActorDef: roles.Actor{Agent: "reviewer", Tier: "edit"}, Candidates: []candidate.Candidate{opus}, Logins: logins},
	}
}

func TestChainRoundSettingsValidate(t *testing.T) {
	t.Parallel()
	if err := chainSettingsFixture().Validate(); err != nil {
		t.Fatalf("good settings refused: %v", err)
	}
	edit := func(actor string, f func(*RoundSettings)) func(ChainRoundSettings) {
		return func(c ChainRoundSettings) {
			s := c[actor]
			f(&s)
			c[actor] = s
		}
	}
	for _, tc := range []struct {
		name string
		edit func(ChainRoundSettings)
		want string
	}{
		{"empty", func(c ChainRoundSettings) { delete(c, "builder"); delete(c, "reviewer") }, "there are none"},
		{"many actors", func(c ChainRoundSettings) {
			for i := range maxChainActors {
				c[fmt.Sprintf("extra%d", i)] = c["reviewer"]
			}
		}, "over the cap"},
		{"another actor's entry", func(c ChainRoundSettings) { c["planner"] = c["reviewer"] }, "names another actor"},
		{"a later step is checked too", edit("reviewer", func(s *RoundSettings) { s.Candidates = nil }), "no candidates"},
		{"a later step's secret", edit("reviewer", func(s *RoundSettings) {
			s.Candidates[0].ExtraArgs = []string{"--api-key", "x"}
		}), "key or token"},
		{"check", edit("builder", func(s *RoundSettings) { s.Check = "make check" }), "step of its workflow"},
		{"repairs", edit("builder", func(s *RoundSettings) { s.Repairs = 1 }), "step of its workflow"},
		{"one candidate, two settings", edit("reviewer", func(s *RoundSettings) { s.Candidates[0].MaxConcurrency = 2 }), "different settings"},
		{"one name, two candidates", edit("reviewer", func(s *RoundSettings) { s.Candidates[0].Model = "sonnet" }), "opus"},
		{"one pool, two logins", edit("reviewer", func(s *RoundSettings) {
			s.Logins = map[string][]string{"claude/anthropic": {"home"}}
		}), "different logins"},
		{"one agent, two texts", func(c ChainRoundSettings) {
			for i, actor := range []string{"builder", "reviewer"} {
				edit(actor, func(s *RoundSettings) {
					s.Agents = map[string]AgentBundle{"mine": {
						Entry: roles.AgentEntry{Shape: "writer", Native: map[string]roles.DefRow{"claude": {Agent: "mine"}}},
						Files: map[string][]byte{"claude": []byte(strings.Repeat("x", i+1))},
					}}
				})(c)
			}
		}, "different agents"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := chainSettingsFixture()
			tc.edit(c)
			err := c.Validate()
			if !errors.Is(err, ErrBadSettings) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate = %v, want a refusal with %q", err, tc.want)
			}
		})
	}
}

func TestChainRoundSettingsReadStrictly(t *testing.T) {
	t.Parallel()
	body, err := json.Marshal(chainSettingsFixture())
	if err != nil {
		t.Fatal(err)
	}
	var back ChainRoundSettings
	if err := json.Unmarshal(body, &back); err != nil || back.Validate() != nil || len(back) != 2 {
		t.Fatalf("round trip = %v, %v", back, err)
	}
	entry := func(actor string) string { return fmt.Sprintf("%q:{}", actor) }
	var many []string
	for i := range maxChainActors + 1 {
		many = append(many, entry(fmt.Sprintf("a%d", i)))
	}
	for _, tc := range []struct{ name, body, want string }{
		{"a member only a newer relevo knows", `{"builder":{"actor":"builder","budget":3}}`, "upgrade relevo on the server"},
		{"an actor twice", "{" + entry("builder") + "," + entry("builder") + "}", "twice"},
		{"too many actors", "{" + strings.Join(many, ",") + "}", "at most"},
		{"a list", `[]`, "by actor"},
		{"the whole map is over the cap", `{"builder":{"check":"` + strings.Repeat("x", MaxChainSettingsBytes) + `"}}`, "for the chain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c ChainRoundSettings
			err := json.Unmarshal([]byte(tc.body), &c)
			if !errors.Is(err, ErrBadSettings) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Unmarshal = %v, want a refusal with %q", err, tc.want)
			}
		})
	}
	if err := json.Unmarshal([]byte(`null`), &back); err != nil || back != nil {
		t.Errorf("null = %v, %v, want none", back, err)
	}
}

func TestChainRegistryKeepsEachActorsOrder(t *testing.T) {
	t.Parallel()
	c := chainSettingsFixture()
	set, err := c.Together().CandidateSet()
	if err != nil {
		t.Fatal(err)
	}
	reg, err := c.Registry(set, harness.TierYolo)
	if err != nil {
		t.Fatal(err)
	}
	for actor, want := range map[string][]string{
		"builder":  {"codex/openai/gpt", "claude/anthropic/opus"},
		"reviewer": {"claude/anthropic/opus"},
	} {
		role, _ := reg.Role(actor)
		if !slices.Equal(role.Resolved, want) {
			t.Errorf("%s runs %v, want %v", actor, role.Resolved, want)
		}
	}
}

// The bounds themselves are taken, and a value that is no number is left to the
// workflow, which knows the param's kind.
func TestChainBudgetOver(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		corrections, regate, name string
		highest                   int
	}{
		{"0", "0", "", 0},
		{"20", "10", "", 0},
		{"21", "10", "max_corrections", 20},
		{"-1", "10", "max_corrections", 20},
		{"20", "11", "regate", 10},
		{"20", "-1", "regate", 10},
		{"", "many", "", 0},
	} {
		values := map[string]string{"max_corrections": tc.corrections, "regate": tc.regate}
		if name, highest := ChainBudgetOver(func(p string) string { return values[p] }); name != tc.name || highest != tc.highest {
			t.Errorf("%v: %q up to %d, want %q up to %d", values, name, highest, tc.name, tc.highest)
		}
	}
}
