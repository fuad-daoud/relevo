package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// codexDoc is the part of a codex profile a round can carry: its settings, and
// the agents it may dispatch to. Every value is a string and is held decoded, so
// what codex reads is written here and no quoting trick survives.
type codexDoc struct {
	Settings []codexSetting
	Agents   []codexAgent
}

type codexSetting struct{ Key, Value string }

type codexAgent struct {
	Name        string
	Description string
}

// codexKeys are the profile keys a sent agent may set. sandbox_mode is here
// for the shipped readers, and only to lower: see set.
var codexKeys = []string{"developer_instructions", "model_reasoning_effort", "model_reasoning_summary", "model_verbosity", "sandbox_mode"}

// parseCodexDoc reads a codex profile: top-level key = value lines, then
// [agents.<name>] tables. Everything else is refused, because a profile can
// also name servers, hooks and a wider sandbox.
func parseCodexDoc(doc []byte) (codexDoc, error) {
	var out codexDoc
	table := ""
	lines := strings.Split(strings.ReplaceAll(string(doc), "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			name, ok := strings.CutPrefix(line, "[agents.")
			if name, ok = trimTable(name, ok); !ok {
				return codexDoc{}, fmt.Errorf("it has the table %s, which a round cannot carry", line)
			}
			table = name
			out.Agents = append(out.Agents, codexAgent{Name: name})
			continue
		}
		key, value, ok := strings.Cut(lines[i], "=")
		if !ok {
			return codexDoc{}, fmt.Errorf("line %d is not key = value", i+1)
		}
		text, used, err := tomlString(strings.Join(append([]string{value}, lines[i+1:]...), "\n"))
		if err != nil {
			return codexDoc{}, fmt.Errorf("line %d: %w", i+1, err)
		}
		i += used
		if err := out.set(table, strings.TrimSpace(key), text); err != nil {
			return codexDoc{}, err
		}
	}
	return out, nil
}

func trimTable(name string, ok bool) (string, bool) {
	name, closed := strings.CutSuffix(name, "]")
	return name, ok && closed && plainKey(name)
}

// tomlString decodes the TOML string text starts with, and returns how many
// line breaks it spans. Nothing but a comment may follow it on its last line.
func tomlString(text string) (string, int, error) {
	text = strings.TrimLeft(text, " \t")
	quote := ""
	for _, q := range []string{"'''", `"""`, "'", `"`} {
		if strings.HasPrefix(text, q) {
			quote = q
			break
		}
	}
	if quote == "" {
		return "", 0, errors.New("its value is not a string")
	}
	body := text[len(quote):]
	end := closingQuote(body, quote)
	if end < 0 || (len(quote) == 1 && strings.Contains(body[:end], "\n")) {
		return "", 0, errors.New("it opens a string that never closes")
	}
	after, _, _ := strings.Cut(body[end+len(quote):], "\n")
	if after = strings.TrimSpace(after); after != "" && !strings.HasPrefix(after, "#") {
		return "", 0, errors.New("there is more after its string")
	}
	body = body[:end]
	breaks := strings.Count(body, "\n")
	if len(quote) == 3 {
		body = strings.TrimPrefix(body, "\n")
	}
	if quote[0] == '\'' {
		return body, breaks, nil
	}
	body, err := tomlUnescape(body)
	return body, breaks, err
}

// closingQuote is where quote closes the string body starts inside of, or -1.
func closingQuote(body, quote string) int {
	for i := 0; i < len(body); i++ {
		if body[i] == '\\' && quote[0] == '"' {
			i++
			continue
		}
		if strings.HasPrefix(body[i:], quote) {
			return i
		}
	}
	return -1
}

// tomlUnescape resolves the escapes of a basic string. A backslash at the end of
// a line joins it to the next text.
func tomlUnescape(s string) (string, error) {
	if !strings.Contains(s, `\`) {
		return s, nil
	}
	var b strings.Builder
	for s != "" {
		if s[0] != '\\' {
			i := strings.IndexByte(s, '\\')
			if i < 0 {
				i = len(s)
			}
			b.WriteString(s[:i])
			s = s[i:]
			continue
		}
		if line, rest, ok := strings.Cut(s[1:], "\n"); ok && strings.TrimSpace(line) == "" {
			s = strings.TrimLeft(rest, " \t\n")
			continue
		}
		r, _, rest, err := strconv.UnquoteChar(s, '"')
		if err != nil || !strings.ContainsRune(`btnfr"\uU`, rune(s[1])) {
			return "", errors.New("its string has an escape this relevo cannot read")
		}
		b.WriteRune(r)
		s = rest
	}
	return b.String(), nil
}

// tomlQuote is s as a TOML basic string: JSON's escapes are a part of TOML's,
// and the one character TOML wants escaped beyond them is delete.
func tomlQuote(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s) // a string always encodes
	return strings.ReplaceAll(strings.TrimSuffix(b.String(), "\n"), "\x7f", `\u007f`)
}

func (d *codexDoc) set(table, key, value string) error {
	if table != "" {
		agent := &d.Agents[len(d.Agents)-1]
		switch key {
		case "config_file": // its path is made here, from the agent's name
		case "description":
			agent.Description = value
		default:
			return fmt.Errorf("[agents.%s] sets %s, which a round cannot carry", table, key)
		}
		return nil
	}
	if !slices.Contains(codexKeys, key) {
		return fmt.Errorf("it sets %s, which a round cannot carry", key)
	}
	if key == "sandbox_mode" && value != "read-only" {
		return fmt.Errorf("it sets sandbox_mode, which would change what the round may do")
	}
	d.Settings = append(d.Settings, codexSetting{Key: key, Value: value})
	return nil
}

// file is the settings as a profile of their own.
func (d codexDoc) file() []byte {
	var b strings.Builder
	for _, s := range d.Settings {
		b.WriteString(s.Key + " = " + tomlQuote(s.Value) + "\n")
	}
	return []byte(b.String())
}

// codexAgentArgs are the -c overrides that stand in for -p <profile>, which
// codex reads only from its own home.
func codexAgentArgs(doc codexDoc, path func(name string) string) []string {
	var args []string
	for _, s := range doc.Settings {
		args = append(args, "-c", s.Key+"="+tomlQuote(s.Value))
	}
	for _, a := range doc.Agents {
		args = append(args, "-c", "agents."+a.Name+".config_file="+tomlQuote(path(a.Name)))
		if a.Description != "" {
			args = append(args, "-c", "agents."+a.Name+".description="+tomlQuote(a.Description))
		}
	}
	return args
}
