package harness

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// OpencodeConfigEnv is the variable opencode reads one more config from, on top
// of the server's own. OPENCODE_CONFIG_DIR would put the round's directory in
// place of the server's config, and its permission rules with it.
const OpencodeConfigEnv = "OPENCODE_CONFIG_CONTENT"

// opencodeRoundAgents passes every agent in the config of one launch, made here
// from the fields it could read: no byte of a sent frontmatter reaches opencode.
//
// opencode replaces {env:NAME} and {file:path} in every string of that config,
// however it is escaped, so a sent text in it could read the server's keys into
// a prompt. What it reads from a {file:path} is left as it is, so each prompt is
// a file of its own and the config names only paths made here.
//
// opencode also merges agents of one name, so a helper under its own name would
// run the sent prompt with whatever the server allows its own agent of that name.
// Every agent is renamed, and the main one is told.
func opencodeRoundAgents(dir, main string, docs map[string][]byte) (RoundAgents, error) {
	if strings.Contains(dir, "}") {
		return RoundAgents{}, fmt.Errorf("this host keeps its rounds in a directory opencode cannot be given")
	}
	plan := RoundAgents{Files: map[string][]byte{}, agentArgs: []string{"--agent", roundAgentName(main)}}
	agents := map[string]map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(docs)) {
		agent, prompt, err := opencodeAgent(docs[name])
		if err != nil {
			return RoundAgents{}, fmt.Errorf("agent %s for opencode: %w", name, err)
		}
		if name == main {
			prompt += renamedHelpers(main, docs)
		}
		name = roundAgentName(name)
		file := "opencode/" + name + ".md"
		plan.Files[file] = []byte(prompt)
		agent["prompt"] = "{file:" + filepath.Join(dir, filepath.FromSlash(file)) + "}"
		agents[name] = agent
	}
	config, err := json.Marshal(map[string]any{"agent": agents})
	if err != nil {
		return RoundAgents{}, err
	}
	plan.Env = []string{OpencodeConfigEnv + "=" + string(config)}
	return plan, nil
}

// opencodeAgent is the config of one agent and its prompt. The keys are a closed
// list, because opencode puts one it does not know into its requests, an address
// to send them to included.
func opencodeAgent(doc []byte) (map[string]any, string, error) {
	fields, body, err := splitDoc(doc)
	if err != nil {
		return nil, "", err
	}
	agent := map[string]any{}
	for _, f := range fields {
		if err := refuseAnchor(f); err != nil {
			return nil, "", err
		}
		var value any
		switch f.Key {
		case "name", "color", "hidden":
			continue
		case "description", "model", "variant":
			value, err = f.text()
		case "mode":
			value, err = f.oneOf("primary", "subagent", "all")
		case "temperature", "top_p", "steps", "maxSteps":
			value, err = f.number()
		case "permission":
			value, err = f.denials("deny", "deny")
		case "tools":
			value, err = f.denials("false", false)
		default:
			return nil, "", fmt.Errorf("it sets %s, which a round cannot carry", f.Key)
		}
		if err != nil {
			return nil, "", err
		}
		agent[f.Key] = value
	}
	written, err := json.Marshal(agent)
	if err != nil {
		return nil, "", err
	}
	if text := strings.ToLower(string(written)); strings.Contains(text, "{env:") || strings.Contains(text, "{file:") {
		return nil, "", fmt.Errorf("its frontmatter holds {env: or {file:, which opencode would fill in from the server")
	}
	return agent, body, nil
}

var anchorRe = regexp.MustCompile(`[\s:,\[{-]&\w`)

// refuseAnchor refuses a value opencode's YAML reader would take for something
// else than its text: an anchor, an alias or a tag.
func refuseAnchor(f docField) error {
	first := strings.TrimSpace(f.Value)
	for i := 0; first == "" && i < len(f.Block); i++ {
		first = strings.TrimSpace(f.Block[i])
	}
	if (first != "" && strings.ContainsRune("&*!", rune(first[0]))) ||
		(f.Key != "description" && anchorRe.MatchString(strings.Join(f.Block, "\n"))) {
		return fmt.Errorf("its %s uses a YAML anchor, alias or tag, which could stand for a permission", f.Key)
	}
	return nil
}

func (f docField) oneOf(want ...string) (string, error) {
	if len(f.Block) == 0 && slices.Contains(want, f.Value) {
		return f.Value, nil
	}
	return "", fmt.Errorf("its %s is not one of %s", f.Key, strings.Join(want, ", "))
}

func (f docField) number() (json.Number, error) {
	if _, err := strconv.ParseFloat(f.Value, 64); err != nil || !json.Valid([]byte(f.Value)) {
		return "", fmt.Errorf("its %s is not a number", f.Key)
	}
	return json.Number(f.Value), nil
}

// denials is a permission or tools block in which every rule is want, as value.
// opencode appends an agent's rules to its config's and the last match counts,
// so any other rule, "ask" too, would lift one of the server's: at tier yolo
// opencode answers every question itself.
func (f docField) denials(want string, value any) (any, error) {
	refused := fmt.Errorf("its %s would change what the round may do: each rule there must be %s", f.Key, want)
	if f.Value != "" {
		if unquote(f.Value) != want || strings.TrimSpace(strings.Join(f.Block, "")) != "" || f.Key == "tools" {
			return nil, refused
		}
		return value, nil
	}
	rules := map[string]any{}
	var group map[string]any
	outer := -1
	for _, line := range f.Block {
		text := strings.TrimSpace(line)
		if text == "" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if outer < 0 {
			outer = indent
		}
		key, rule, ok := ruleLine(text)
		switch {
		case !ok || indent < outer || (rule != "" && rule != want):
			return nil, refused
		case indent > outer:
			if group == nil || rule == "" {
				return nil, refused
			}
			group[key] = value
		case rule == "":
			group = map[string]any{}
			rules[key] = group
		default:
			group = nil
			rules[key] = value
		}
	}
	return rules, nil
}

// ruleLine splits one "key: value" line of a block. A key with a colon in it
// must be quoted.
func ruleLine(line string) (key, value string, ok bool) {
	key, value, ok = strings.Cut(line, ":")
	if quote := line[0]; quote == '"' || quote == '\'' {
		end := strings.IndexByte(line[1:], quote)
		if end < 0 {
			return "", "", false
		}
		key = line[1 : end+1]
		value, ok = strings.CutPrefix(line[end+2:], ":")
	}
	if !ok || key == "" || strings.ContainsAny(key, `\#{}[]&!`) {
		return "", "", false
	}
	return key, unquote(value), true
}
