package harness

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// sentArgs is what one kind takes in extra arguments that came from another
// machine: a closed list, because a harness's next version has flags nobody
// here has read. A flag is on it only if it can neither widen what the round may
// do on the server or reach from it nor leave something behind there. codex's
// web_search passes: the provider searches, not the server.
type sentArgs struct {
	// flags take no value, values take exactly one.
	flags  []string
	values []string
	// config are the flags that set one setting as key=value, and safeKeys the
	// only keys a sender may set through them.
	config   []string
	safeKeys []string
}

var sentArgRules = map[string]sentArgs{
	"claude": {
		flags:  []string{"--verbose"},
		values: []string{"--effort", "--fallback-model", "--max-turns", "--max-thinking-tokens", "--max-budget-usd"},
	},
	"agy":      {values: []string{"--effort"}},
	"opencode": {values: []string{"--variant"}},
	"codex": {
		config: []string{"-c", "--config"},
		safeKeys: []string{"model_reasoning_effort", "model_reasoning_summary", "model_verbosity",
			"model_context_window", "model_auto_compact_token_limit", "service_tier", "web_search", "tools.web_search"},
	},
	"muse": {
		flags:  []string{"--parallel-tool-calls", "--no-parallel-tool-calls"},
		values: []string{"--reasoning-effort", "--effort"},
	},
}

// SentArgsRefusal says why extra may not be run for a machine that sent it, or
// "" when it may. ExtraArgsPermissionFlag names the flags that catch a slip in a
// person's own config. Here the arguments are somebody else's, so whatever is
// not known to be harmless is refused, at every tier.
func (h Harness) SentArgsRefusal(extra []string) string {
	rules := sentArgRules[h.Kind]
	for i := 0; i < len(extra); i++ {
		name, value, hasValue := strings.Cut(extra[i], "=")
		if f := h.ExtraArgsPermissionFlag(extra[i : i+1]); f != "" || namesFlag(name, h.PermissionFlags()) {
			return "extra_args carries the permission flag " + name
		}
		if slices.Contains(rules.flags, extra[i]) {
			continue
		}
		takesValue := slices.Contains(rules.values, name)
		isConfig := slices.Contains(rules.config, name)
		switch {
		case !strings.HasPrefix(name, "-"):
			// Not repeated: a stray word can be a key.
			return "extra_args holds a word that is no flag's value"
		case !takesValue && !isConfig:
			return fmt.Sprintf("extra_args carries %.40q; a server takes only %s for %s from another machine", name, rules.known(), h.Kind)
		case !hasValue:
			// A dash would make the harness read a flag where a value was judged.
			if i++; i == len(extra) || strings.HasPrefix(extra[i], "-") {
				return "extra_args carries " + name + " without its value"
			}
			value = extra[i]
		}
		if strings.ContainsFunc(value, unicode.IsControl) {
			return "extra_args holds a value for " + name + " that is not one line of text"
		}
		if key := configKey(value); isConfig && !slices.Contains(rules.safeKeys, key) {
			return fmt.Sprintf("extra_args sets %.60q through %s, which can change what the round may do", key, name)
		}
	}
	return ""
}

func (r sentArgs) known() string {
	return strings.Join(slices.Concat(r.flags, r.values, r.config), ", ")
}

// namesFlag reports whether name is one of flags however many dashes it was
// written with: a parser that takes -mode for --mode must not be a way around
// the list. One-letter flags keep their case and their single dash.
func namesFlag(name string, flags []string) bool {
	if !strings.HasPrefix(name, "-") {
		return false
	}
	bare := strings.TrimLeft(name, "-")
	for _, f := range flags {
		want := strings.TrimLeft(f, "-")
		if bare == want || (len(want) > 1 && strings.EqualFold(bare, want)) {
			return true
		}
	}
	return false
}

// configKey is the key half of key=value, without the spaces and quotes a TOML
// parser drops.
func configKey(setting string) string {
	key, _, _ := strings.Cut(setting, "=")
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(" \t\"'", r) {
			return -1
		}
		return r
	}, key)
}
