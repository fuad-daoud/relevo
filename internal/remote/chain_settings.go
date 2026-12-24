package remote

import (
	"bytes"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strconv"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/roles"
)

// FeatureChainSettings is the WhoAmI.Features token a server advertises when a
// chain runs with the settings its sender sent for every step. A client that
// finds it missing refuses: such a server would run the chain with its own.
const FeatureChainSettings = "chain_settings"

// Caps on the settings of a whole chain. One actor's are held to
// MaxRoundSettingsBytes besides.
const (
	MaxChainSettingsBytes = 8 << 20
	maxChainActors        = 16
)

// The most a server lets a chain spend: correction rounds per plan, and repair
// rounds per check.
const (
	MaxChainCorrections = 20
	MaxChainRegate      = 10
)

// ChainBudgetOver is the budget of a chain that is out of a server's bounds and its
// highest value, "" when none is. param gives a workflow param's value; one that is
// no number is the workflow's own to refuse. Both sides ask here, so what a machine
// sends is what a server takes.
func ChainBudgetOver(param func(name string) string) (name string, highest int) {
	for _, bound := range []struct {
		param string
		max   int
	}{{"max_corrections", MaxChainCorrections}, {"regate", MaxChainRegate}} {
		n, err := strconv.Atoi(param(bound.param))
		if err == nil && (n < 0 || n > bound.max) {
			return bound.param, bound.max
		}
	}
	return "", 0
}

// ChainRoundSettings is what every actor a chain can reach runs with, by actor:
// the correction, scan and planner steps have theirs from the start, so no step
// late in a chain finds none.
type ChainRoundSettings map[string]RoundSettings

// UnmarshalJSON reads every actor's settings the way one round's are read, so a
// member this relevo does not know is refused here too.
func (c *ChainRoundSettings) UnmarshalJSON(body []byte) error {
	if len(body) > MaxChainSettingsBytes {
		return badSettings("%d bytes for the chain, over the %d cap", len(body), MaxChainSettingsBytes)
	}
	raws, err := rawByActor(body)
	if err != nil {
		return err
	}
	if raws == nil {
		*c = nil
		return nil
	}
	out := make(ChainRoundSettings, len(raws))
	for _, actor := range slices.Sorted(maps.Keys(raws)) {
		if out[actor], err = ParseRoundSettings(raws[actor]); err != nil {
			return err
		}
	}
	*c = out
	return nil
}

// rawByActor splits the map without reading an entry. An actor named twice is
// refused, and the count is held to the cap before any entry is read.
func rawByActor(body []byte) (map[string]json.RawMessage, error) {
	if string(bytes.TrimSpace(body)) == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, badSettings("want the settings of a chain by actor")
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, badSettings("%v", err)
		}
		actor, _ := tok.(string)
		if _, twice := out[actor]; twice {
			return nil, badSettings("actor %.64q has settings twice", actor)
		}
		if len(out) == maxChainActors {
			return nil, badSettings("a chain has at most %d actors", maxChainActors)
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, badSettings("%v", err)
		}
		out[actor] = raw
	}
	return out, nil
}

// Validate refuses settings that break a rule both sides hold to, for every
// actor, and a map whose actors disagree about something they share.
func (c ChainRoundSettings) Validate() error {
	if len(c) == 0 {
		return badSettings("there are none")
	}
	if len(c) > maxChainActors {
		return badSettings("%d actors, over the cap of %d", len(c), maxChainActors)
	}
	for _, actor := range slices.Sorted(maps.Keys(c)) {
		s := c[actor]
		if s.Actor != actor {
			return badSettings("the entry of actor %.64q names another actor", actor)
		}
		if err := s.Validate(); err != nil {
			return err
		}
		if s.Check != "" || s.Repairs != 0 {
			return badSettings("actor %s: a chain's check is a step of its workflow", actor)
		}
	}
	if err := c.checkShared(); err != nil {
		return err
	}
	set, err := c.Together().CandidateSet()
	if err != nil {
		return err
	}
	_, err = c.Registry(set, harness.TierYolo)
	return err
}

// checkShared refuses two actors that send different things under one name: a
// chain runs with one set of candidates, agents and logins.
func (c ChainRoundSettings) checkShared() error {
	candidates := map[string]candidate.Candidate{}
	agents := map[string]AgentBundle{}
	logins := map[string][]string{}
	for _, actor := range slices.Sorted(maps.Keys(c)) {
		s := c[actor]
		for _, cand := range s.Candidates {
			ref := cand.Ref().String()
			if have, ok := candidates[ref]; ok && !reflect.DeepEqual(have, cand) {
				return badSettings("two actors have candidate %s with different settings", candidateLabel(cand))
			}
			candidates[ref] = cand
		}
		for name, a := range s.Agents {
			if have, ok := agents[name]; ok && !reflect.DeepEqual(have, a) {
				return badSettings("two actors have different agents named %.64q", name)
			}
			agents[name] = a
		}
		for _, cand := range s.Candidates {
			pool := LoginPool(cand.Harness, cand.Provider)
			if have, ok := logins[pool]; ok && !slices.Equal(have, s.Logins[pool]) {
				return badSettings("two actors name different logins of %s", pool)
			}
			logins[pool] = s.Logins[pool]
		}
	}
	return nil
}

// Together is the candidates and logins of every actor as one round's settings,
// for what does not depend on the actor.
func (c ChainRoundSettings) Together() RoundSettings {
	out := RoundSettings{Logins: map[string][]string{}}
	seen := map[string]bool{}
	for _, actor := range slices.Sorted(maps.Keys(c)) {
		for _, cand := range c[actor].Candidates {
			if ref := cand.Ref().String(); !seen[ref] {
				seen[ref] = true
				out.Candidates = append(out.Candidates, cand)
			}
		}
		maps.Copy(out.Logins, c[actor].Logins)
	}
	return out
}

// Registry is the registry a chain resolves against: every actor of it, each
// with its own candidates in its own order. maxTier is the host's ceiling; a
// tier above it must be lowered before.
func (c ChainRoundSettings) Registry(set *candidate.Set, maxTier harness.Tier) (*roles.Registry, error) {
	agents := map[string]roles.AgentEntry{}
	actors := make(map[string]roles.Actor, len(c))
	for name, s := range c {
		for agent, a := range s.Agents {
			agents[agent] = a.Entry
		}
		def := s.ActorDef
		for _, cand := range s.Candidates {
			def.Candidates = append(def.Candidates, roles.Entry{Candidate: cand.Ref().String()})
		}
		actors[name] = def
	}
	if err := checkRoleSections(actors, agents); err != nil {
		return nil, badSettings("%v", err)
	}
	file, _, err := roles.FromActors(agents, actors)
	if err != nil {
		return nil, badSettings("%v", err)
	}
	reg, err := roles.Build(file, set, policy.Policy{MaxTier: string(maxTier)})
	if err != nil {
		return nil, badSettings("%v", err)
	}
	return reg, nil
}
