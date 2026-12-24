package harness

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// maxArgBytes is the longest single argument or environment variable Linux
// passes to a process. A definition that only fits there cannot be longer.
const maxArgBytes = 128<<10 - 1

// RoundAgents is how one launch runs agents that came with its round: the files
// it needs on disk, by a path below the round's own agent directory, the
// environment that points the harness at them, and what changes in the argv.
// Nothing is ever put in the harness's own home.
type RoundAgents struct {
	Files map[string][]byte
	Env   []string
	// agentArgs take the place of the selector pair (--agent <name>, -p <name>).
	agentArgs []string
	// definition is the body of the definition for a kind that takes it as an
	// argument.
	definition string
}

// PlanRoundAgents works out how kind runs the agent main, given every agent
// document the round has and the directory its files will be written to. It
// writes nothing. An error is the reason this kind cannot run the agent.
func PlanRoundAgents(kind, dir, main string, docs map[string][]byte) (RoundAgents, error) {
	if _, ok := docs[main]; !ok {
		return RoundAgents{}, fmt.Errorf("no definition of agent %s for %s was sent", main, kind)
	}
	var plan RoundAgents
	var err error
	switch kind {
	case "claude":
		plan, err = claudeRoundAgents(main, docs)
	case "opencode":
		plan, err = opencodeRoundAgents(dir, main, docs)
	case "agy":
		plan, err = agyRoundAgents(dir, main, docs)
	case "codex":
		plan, err = codexRoundAgents(dir, main, docs)
	case "muse":
		plan.definition, err = museDefinition(docs[main])
	default:
		err = fmt.Errorf("unknown harness %q", kind)
	}
	if err != nil {
		return RoundAgents{}, err
	}
	for _, a := range slices.Concat(plan.agentArgs, plan.Env, []string{plan.definition}) {
		if len(a) > maxArgBytes {
			return RoundAgents{}, fmt.Errorf("agent %s is too long to pass to %s", main, kind)
		}
	}
	return plan, nil
}

// WithRoundAgents is l running the agents of r instead of the installed ones.
func (l Launch) WithRoundAgents(r RoundAgents) Launch {
	if len(r.agentArgs) == 0 {
		return l
	}
	selector := "--agent"
	if l.Kind == "codex" {
		selector = "-p"
	}
	i := slices.Index(l.Print, selector)
	if i < 0 || i+2 > len(l.Print) {
		return l
	}
	l.Print = slices.Concat(l.Print[:i], r.agentArgs, l.Print[i+2:])
	l.PromptAt = slices.Index(l.Print, PromptPlaceholder)
	return l
}

// Definition is the definition text the argv carries, for a kind that takes it
// there.
func (r RoundAgents) Definition() string { return r.definition }

// roundAgentName is the name an agent of the round runs under where a harness
// merges or chooses between same-named agents of several directories: no
// installed agent may stand in for the sent one.
func roundAgentName(name string) string { return "round-" + name }

// renamedHelpers tells the main agent what the agents its text names are called
// here, "" when it came alone.
func renamedHelpers(main string, docs map[string][]byte) string {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(docs)) {
		if name != main {
			names = append(names, roundAgentName(name)+" for "+name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "\n\nThe agents you may start have other names in this round. Use " + strings.Join(names, ", ") + ".\n"
}

// claudeRoundAgents passes every agent inline: --agents outranks an installed
// agent of the same name and leaves nothing on disk.
func claudeRoundAgents(main string, docs map[string][]byte) (RoundAgents, error) {
	agents := map[string]map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(docs)) {
		agent, err := claudeAgent(docs[name])
		if err != nil {
			return RoundAgents{}, fmt.Errorf("agent %s for claude: %w", name, err)
		}
		agents[name] = agent
	}
	body, err := json.Marshal(agents)
	if err != nil {
		return RoundAgents{}, err
	}
	return RoundAgents{agentArgs: []string{"--agents", string(body), "--agent", main}}, nil
}

func claudeAgent(doc []byte) (map[string]any, error) {
	fields, body, err := splitDoc(doc)
	if err != nil {
		return nil, err
	}
	agent := map[string]any{"description": "", "prompt": body}
	for _, f := range fields {
		var value any
		switch f.Key {
		case "name", "color":
			continue
		case "description", "model", "effort":
			value, err = f.text()
		case "tools", "disallowedTools", "skills":
			value, err = f.list()
		default:
			return nil, fmt.Errorf("it sets %s, which a round cannot carry", f.Key)
		}
		if err != nil {
			return nil, err
		}
		agent[f.Key] = value
	}
	return agent, nil
}

func codexRoundAgents(dir, main string, docs map[string][]byte) (RoundAgents, error) {
	parsed := map[string]codexDoc{}
	for _, name := range slices.Sorted(maps.Keys(docs)) {
		doc, err := parseCodexDoc(docs[name])
		if err != nil {
			return RoundAgents{}, fmt.Errorf("agent %s for codex: %w", name, err)
		}
		parsed[name] = doc
	}
	if len(parsed[main].Settings) == 0 {
		return RoundAgents{}, fmt.Errorf("agent %s for codex has no instructions", main)
	}
	plan := RoundAgents{Files: map[string][]byte{}}
	for _, a := range parsed[main].Agents {
		helper, ok := parsed[a.Name]
		if !ok {
			return RoundAgents{}, fmt.Errorf("no definition of agent %s for codex was sent", a.Name)
		}
		if len(helper.Agents) > 0 {
			return RoundAgents{}, fmt.Errorf("agent %s for codex has agents of its own, which a round cannot carry", a.Name)
		}
		plan.Files["codex/"+a.Name+".config.toml"] = helper.file()
	}
	plan.agentArgs = codexAgentArgs(parsed[main], func(name string) string {
		return filepath.Join(dir, "codex", name+".config.toml")
	})
	return plan, nil
}

// museDefinition is the prompt text of a muse agent file. muse takes one
// definition per run and no directory of others, so what the agent dispatches
// to is whatever that muse has.
func museDefinition(doc []byte) (string, error) {
	_, body, err := splitDoc(doc)
	// muse replaces a setting that is ${VAR} as a whole by that variable of the
	// server.
	if t := strings.TrimSpace(body); err == nil && strings.HasPrefix(t, "${") && strings.HasSuffix(t, "}") {
		return "", fmt.Errorf("its text is a variable reference")
	}
	return body, err
}
