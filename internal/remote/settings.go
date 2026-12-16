package remote

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/roles"
)

// FeatureRoundSettings is the WhoAmI.Features token a server advertises when a
// round runs with what its sender decided. A client that finds it missing
// refuses: such a server would run the round with its own candidates.
const FeatureRoundSettings = "round_settings"

// Caps on one round's settings. The agent caps must agree with the ones
// internal/config holds agent files to, or a machine could store an agent it
// cannot send.
const (
	MaxAgentFileBytes     = 256 << 10
	MaxAgentsBytes        = 2 << 20
	MaxRoundSettingsBytes = 4 << 20
	maxCandidates         = 64
	maxAgents             = 32
	maxListItems          = 64
	maxItemBytes          = 4 << 10
	maxCheckBytes         = 16 << 10
	maxTimeoutMS          = 7 * 24 * 60 * 60 * 1000
	maxRepairs            = 100
)

// ErrBadSettings is wrapped by every refusal of a round's settings.
var ErrBadSettings = errors.New("round settings")

// RoundSettings is what one round runs with, decided on the machine that sends
// it: everything but the tools, the logins and the limits, which are the
// server's own.
type RoundSettings struct {
	Actor    string      `json:"actor"`
	ActorDef roles.Actor `json:"actor_def"`
	// Agents are the agents the actor runs and dispatches to. One relevo ships
	// is named by the actor alone and not sent.
	Agents map[string]AgentBundle `json:"agents,omitempty"`
	// Candidates are complete and in the order to try. ActorDef.Candidates is
	// always empty, so there is one order.
	Candidates []candidate.Candidate `json:"candidates"`
	// Logins names the accounts a pool ("harness/provider") may draw on, in
	// order. A name is all that is ever sent; a pool without an entry takes the
	// login the server has.
	Logins    map[string][]string `json:"logins,omitempty"`
	Check     string              `json:"check,omitempty"`
	TimeoutMS int                 `json:"timeout_ms,omitempty"`
	Repairs   int                 `json:"repairs,omitempty"`
}

// AgentBundle is one agents entry and the file it names for each harness kind,
// keyed by the kind: no path is ever sent.
type AgentBundle struct {
	Entry roles.AgentEntry  `json:"entry"`
	Files map[string][]byte `json:"files,omitempty"`
}

// ServerLogin is one login a server has, by name.
type ServerLogin struct {
	Harness string `json:"harness"`
	Name    string `json:"name"`
}

// LoginPool is the Logins key of one harness and provider.
func LoginPool(kind, provider string) string { return kind + "/" + provider }

// ParseRoundSettings reads settings another machine sent or this one stored. A
// member this relevo does not know is refused: it could be a limit the sender
// expects to be kept.
func ParseRoundSettings(body []byte) (RoundSettings, error) {
	var s RoundSettings
	if len(body) > MaxRoundSettingsBytes {
		return s, badSettings("%d bytes, over the %d cap", len(body), MaxRoundSettingsBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		if strings.Contains(err.Error(), "unknown field") {
			return RoundSettings{}, badSettings("%v, which a newer relevo sent; upgrade relevo on the server", err)
		}
		return RoundSettings{}, badSettings("%v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return RoundSettings{}, badSettings("there is data after the settings")
	}
	return s, nil
}

// Candidate set and registry are derived, never sent: both sides build them
// with the code that reads a machine's own config, so what that code refuses
// is refused here.

// CandidateSet is the round's candidates as a set.
func (s RoundSettings) CandidateSet() (*candidate.Set, error) {
	body, err := json.Marshal(s.Candidates)
	if err != nil {
		return nil, badSettings("%v", err)
	}
	set, warnings, err := candidate.Parse("sent", body)
	if err != nil {
		return nil, badSettings("%v", err)
	}
	if len(warnings) > 0 {
		return nil, badSettings("%s", strings.Join(warnings, "; "))
	}
	return set, nil
}

// Registry is the one-actor registry the round resolves against. maxTier is
// the host's ceiling; a tier above it must be lowered before.
func (s RoundSettings) Registry(set *candidate.Set, maxTier harness.Tier) (*roles.Registry, error) {
	agents := make(map[string]roles.AgentEntry, len(s.Agents))
	for name, a := range s.Agents {
		agents[name] = a.Entry
	}
	def := s.ActorDef
	for _, c := range s.Candidates {
		def.Candidates = append(def.Candidates, roles.Entry{Candidate: c.Ref().String()})
	}
	if err := checkRoleSections(s.Actor, def, agents); err != nil {
		return nil, badSettings("%v", err)
	}
	file, _, err := roles.FromActors(agents, map[string]roles.Actor{s.Actor: def})
	if err != nil {
		return nil, badSettings("%v", err)
	}
	reg, err := roles.Build(file, set, policy.Policy{MaxTier: string(maxTier)})
	if err != nil {
		return nil, badSettings("%v", err)
	}
	return reg, nil
}

// checkRoleSections runs the two sections through the parsers a config goes
// through, which hold the rules for names, outputs, scopes and skills.
func checkRoleSections(actor string, def roles.Actor, agents map[string]roles.AgentEntry) error {
	body, err := roles.EncodeActors(map[string]roles.Actor{actor: def})
	if err != nil {
		return err
	}
	if _, _, err := roles.ParseActors(body); err != nil {
		return err
	}
	if body, err = roles.EncodeAgents(agents); err != nil {
		return err
	}
	_, _, err = roles.ParseAgents(body)
	return err
}

func badSettings(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrBadSettings}, args...)...)
}
