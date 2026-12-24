package harness

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// agyRoundAgents writes one file per agent into a directory agy is given beside
// its own. agy has no other way to take an agent. Each file is made here from
// the fields it could read, never the bytes that came.
//
// agy reads its own directory too, so a helper under its own name could be the
// server's agent of that name. Every agent is renamed, and the main one is told.
func agyRoundAgents(dir, main string, docs map[string][]byte) (RoundAgents, error) {
	plan := RoundAgents{
		Files:     map[string][]byte{},
		agentArgs: []string{"--agent", roundAgentName(main), "--add-dir", filepath.Join(dir, "agy")},
	}
	for _, name := range slices.Sorted(maps.Keys(docs)) {
		as := roundAgentName(name)
		file, err := agyAgent(as, docs[name])
		if err != nil {
			return RoundAgents{}, fmt.Errorf("agent %s for agy: %w", name, err)
		}
		if name == main {
			file = append(file, renamedHelpers(main, docs)...)
		}
		plan.Files["agy/.agents/agents/"+as+".md"] = file
	}
	return plan, nil
}

// agyAgent is the file of one agent under the name it runs as. agy has other
// keys that start servers and hooks, so the ones it may have are a closed list.
func agyAgent(name string, doc []byte) ([]byte, error) {
	fields, body, err := splitDoc(doc)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("---\nname: " + name + "\n")
	for _, f := range fields {
		var value any
		switch f.Key {
		case "name":
			continue
		case "description", "model":
			value, err = f.text()
		case "mainAgent", "subagent":
			_, err = f.oneOf("true", "false")
			value = json.RawMessage(f.Value)
		case "commandExecutionPolicy":
			value, err = f.oneOf("auto", "sandbox")
		case "tools":
			value, err = f.list()
		default:
			return nil, fmt.Errorf("it sets %s, which a round cannot carry", f.Key)
		}
		if err != nil {
			return nil, err
		}
		// JSON is YAML that reads one way only.
		text, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		b.WriteString(f.Key + ": " + string(text) + "\n")
	}
	b.WriteString("---\n\n" + body)
	return []byte(b.String()), nil
}
