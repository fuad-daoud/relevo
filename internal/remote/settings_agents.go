package remote

import (
	"fmt"
	"maps"
	"slices"

	"github.com/fuad-daoud/relevo/internal/agentsrc"
	"github.com/fuad-daoud/relevo/internal/harness"
)

// AgentDocs returns the definition of every agent spec names, for one harness
// kind: a sent file, one rendered from a sent source, or the one this relevo
// ships. It never looks at what the host has installed. An agent spec only
// dispatches to is left out when there is none for kind.
func (s RoundSettings) AgentDocs(kind string, spec harness.RoleSpec) (map[string][]byte, error) {
	docs := map[string][]byte{}
	for _, name := range append([]string{spec.Definition}, spec.Definitions...) {
		if _, done := docs[name]; done {
			continue
		}
		doc, err := s.agentDoc(kind, name)
		if err != nil {
			return nil, err
		}
		if doc != nil {
			docs[name] = doc
		}
	}
	return docs, nil
}

func (s RoundSettings) agentDoc(kind, name string) ([]byte, error) {
	// In name order: two agents may name one definition, and every start of the
	// round must run the same one.
	for _, key := range slices.Sorted(maps.Keys(s.Agents)) {
		a := s.Agents[key]
		if def, ok := a.Entry.Native[kind]; ok && def.Agent == name {
			if body, ok := a.Files[kind]; ok {
				return body, nil
			}
		}
	}
	if a, ok := s.Agents[name]; ok && a.Entry.Source != "" {
		src, err := agentsrc.Parse([]byte(a.Entry.Source))
		if err != nil {
			return nil, fmt.Errorf("agent %s: %w", name, err)
		}
		return agentsrc.Render(src, kind)
	}
	if doc, err := harness.AgentDoc(name, kind); err == nil {
		return doc, nil
	}
	return nil, nil
}
