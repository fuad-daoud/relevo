package relevo

import (
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/store"
)

// forRound is rt as b's round sees it. Every path that picks, starts or judges
// a round goes through it, or a round sent from another machine would be run
// with this host's own candidates, and a chain with ones edited since it started.
func (rt Runtime) forRound(b store.Binding) Runtime {
	if rt.ForRound == nil {
		rt, _ = ChainRuntime(rt, b, true)
		return rt
	}
	return rt.ForRound(rt, b)
}

// roundAgents is the agents b's round brought for kind, or nil when it runs the
// installed ones.
func (rt Runtime) roundAgents(b store.Binding, kind string, role harness.RoleSpec, write bool) (*harness.RoundAgents, error) {
	if rt.RoundAgents == nil {
		return nil, nil
	}
	return rt.RoundAgents(b, kind, role, write)
}

// agentEnv is the environment a launch needs to find its round's agents.
func agentEnv(agents *harness.RoundAgents) []string {
	if agents == nil {
		return nil
	}
	return agents.Env
}
