package relevo

import (
	"github.com/fuad-daoud/relevo/internal/agentsrc"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/text"
)

// ActorOutput is the output label of the agent actor plays: the shipped
// agent's label, else a custom source agent's `output:`, else defaultOutput.
func ActorOutput(actors map[string]roles.Actor, agents map[string]roles.AgentEntry, actor, definition string) string {
	agent := definition
	if a, ok := actors[actor]; ok {
		agent = a.Agent
	}
	if shipped, ok := roles.Shipped(agent); ok {
		return shipped.Output
	}
	if entry, ok := agents[agent]; ok && entry.Source != "" {
		if src, err := agentsrc.Parse([]byte(entry.Source)); err == nil && src.Output != "" {
			return src.Output
		}
	}
	return text.DefaultOutput
}

// actorOutput is ActorOutput through the loaded config, falling back to the
// shipped labels when it cannot load: the label only words the prompt.
func actorOutput(rt Runtime, actor, definition string) string {
	if rt.RoundOutput != nil {
		return rt.RoundOutput(actor, definition)
	}
	if rt.Config == nil {
		return ActorOutput(nil, nil, actor, definition)
	}
	loaded, err := rt.Config.Load()
	if err != nil {
		return ActorOutput(nil, nil, actor, definition)
	}
	return ActorOutput(loaded.Actors, loaded.Agents, actor, definition)
}

// readerOutputLabel is the output label of the agent a binding's actor plays:
// the resolved definition, else the actor name. The prompt that words the
// reader's artifact directory and the close line that names the artifact both
// call this, so the two labels cannot drift.
//
// A chain's member keeps the label its chain stored also after the chain ended:
// its files were written under it.
func readerOutputLabel(rt Runtime, b store.Binding) string {
	if own, ok := ChainRuntime(rt, b, false); ok {
		rt = own
	}
	actor := b.WriterRole()
	definition := actor
	if spec, err := resolve.BindingSpec(rt.RoleRegistry(), b, b.Builder.Kind); err == nil {
		definition = spec.Definition
	}
	return actorOutput(rt, actor, definition)
}
