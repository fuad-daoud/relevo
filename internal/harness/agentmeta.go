package harness

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// docField is one top-level frontmatter key of an agent file: its value on the
// key's own line, and the indented lines below it.
type docField struct {
	Key   string
	Value string
	Block []string
}

// splitDoc splits an agent file into its frontmatter fields and its body. It
// reads the small part of YAML agent files are written in and refuses the rest:
// a file from another machine that this relevo cannot read is a file whose
// permissions it cannot judge.
func splitDoc(doc []byte) ([]docField, string, error) {
	text := strings.ReplaceAll(string(doc), "\r\n", "\n")
	rest, ok := strings.CutPrefix(text, "---\n")
	if !ok {
		// A harness's own reader may take such a start for frontmatter, and what
		// it would read there was judged by nobody.
		if strings.HasPrefix(strings.TrimLeftFunc(text, spaceOrBOM), "---") {
			return nil, "", fmt.Errorf("it starts with --- but has no frontmatter this relevo can read")
		}
		return nil, text, nil
	}
	head, body, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		return nil, "", fmt.Errorf("its frontmatter has no closing ---")
	}
	var fields []docField
	for _, line := range strings.Split(head, "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			if n := len(fields); n > 0 {
				fields[n-1].Block = append(fields[n-1].Block, "")
			}
			continue
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "- ") {
			if len(fields) == 0 {
				return nil, "", fmt.Errorf("its frontmatter starts with an indented line")
			}
			fields[len(fields)-1].Block = append(fields[len(fields)-1].Block, line)
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok || !plainKey(key) {
			return nil, "", fmt.Errorf("its frontmatter has a line that is not key: value")
		}
		if slices.ContainsFunc(fields, func(f docField) bool { return f.Key == key }) {
			return nil, "", fmt.Errorf("its frontmatter sets %s twice", key)
		}
		fields = append(fields, docField{Key: key, Value: strings.TrimSpace(value)})
	}
	return fields, strings.TrimLeft(body, "\n"), nil
}

func spaceOrBOM(r rune) bool { return unicode.IsSpace(r) || r == '\ufeff' }

func plainKey(key string) bool {
	return key != "" && strings.Trim(key, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") == ""
}

// text is the field's value as one string: a plain, quoted or block scalar.
func (f docField) text() (string, error) {
	switch {
	case strings.HasPrefix(f.Value, ">"), strings.HasPrefix(f.Value, "|"):
		return blockText(f.Block, f.Value[0] == '|'), nil
	case strings.HasPrefix(f.Value, `"`):
		var s string
		if err := json.Unmarshal([]byte(f.Value), &s); err != nil {
			return "", fmt.Errorf("its %s is not a string this relevo can read", f.Key)
		}
		return s, nil
	case strings.HasPrefix(f.Value, "'"):
		inner, ok := strings.CutSuffix(f.Value[1:], "'")
		if !ok {
			return "", fmt.Errorf("its %s is not a string this relevo can read", f.Key)
		}
		return strings.ReplaceAll(inner, "''", "'"), nil
	}
	parts := []string{f.Value}
	for _, line := range f.Block {
		if t := strings.TrimSpace(line); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.TrimSpace(strings.Join(parts, " ")), nil
}

// blockText joins a block scalar's lines: one per line when literal, else
// folded, where only a blank line breaks a paragraph.
func blockText(lines []string, literal bool) string {
	indent := -1
	for _, l := range lines {
		if t := strings.TrimLeft(l, " "); t != "" && (indent < 0 || len(l)-len(t) < indent) {
			indent = len(l) - len(t)
		}
	}
	var b strings.Builder
	for i, l := range lines {
		l = strings.TrimRight(l[min(max(indent, 0), len(l)):], " ")
		switch {
		case i == 0:
		case literal || l == "" || lines[i-1] == "":
			b.WriteString("\n")
		default:
			b.WriteString(" ")
		}
		b.WriteString(l)
	}
	return strings.TrimSpace(b.String())
}

// list is the field's value as a list: [a, b], one "- a" per line, or a, b.
func (f docField) list() ([]string, error) {
	if f.Value == "" {
		var out []string
		for _, line := range f.Block {
			t := strings.TrimSpace(line)
			if t == "" {
				continue
			}
			item, ok := strings.CutPrefix(t, "- ")
			if !ok {
				return nil, fmt.Errorf("its %s is not a list this relevo can read", f.Key)
			}
			out = append(out, unquote(item))
		}
		return out, nil
	}
	inner := f.Value
	if strings.HasPrefix(inner, "[") {
		var ok bool
		if inner, ok = strings.CutSuffix(inner[1:], "]"); !ok {
			return nil, fmt.Errorf("its %s is not a list this relevo can read", f.Key)
		}
	}
	var out []string
	for _, item := range strings.Split(inner, ",") {
		if item = unquote(item); item != "" {
			out = append(out, item)
		}
	}
	return out, nil
}

func unquote(s string) string { return strings.Trim(strings.TrimSpace(s), `"'`) }
