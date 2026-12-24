package harness

import (
	"strings"
	"testing"
)

func TestSentArgsRefusalFindsEverySpelling(t *testing.T) {
	t.Parallel()
	for _, h := range All() {
		for _, flag := range h.PermissionFlags() {
			bare := strings.TrimLeft(flag, "-")
			spellings := [][]string{{flag}, {flag, "x"}, {flag + "=x"}, {"--effort", flag}, {"-" + bare + "=x"}, {"--" + bare}, {"--"}, {"-"}}
			if len(bare) == 1 {
				spellings = append(spellings, []string{flag + "danger"})
			} else {
				spellings = append(spellings, []string{strings.ToUpper(flag)})
			}
			for _, extra := range spellings {
				if h.SentArgsRefusal(extra) == "" {
					t.Errorf("%s: %q was not refused", h.Kind, extra)
				}
			}
		}
		if why := h.SentArgsRefusal(nil); why != "" {
			t.Errorf("%s: no arguments refused: %s", h.Kind, why)
		}
	}
}

// A flag no list names is refused, so a harness's next version adds nothing a
// sender may use.
func TestSentArgsRefusalTakesOnlyKnownFlags(t *testing.T) {
	t.Parallel()
	unsafe := map[string][]string{
		"codex":    {"--trust", "--ignore-rules", "--enable", "--remote", "--cloud", "--worktree", "--ignore-user-config", "-p", "--yolo", "-C"},
		"opencode": {"--server", "--worktree", "-s", "--agent", "--fork"},
		"muse":     {"--approval-judge", "--base-url", "--enable-shell-tool", "--agents"},
		"claude":   {"--cloud", "--remote-control", "--teleport", "--bare", "--settings", "--mcp-config", "--tools", "-r"},
		"agy":      {"--remote-agent", "--remote-control", "-c", "-r", "--resume", "--settings", "--add-dir"},
	}
	for _, h := range All() {
		if len(unsafe[h.Kind]) == 0 {
			t.Errorf("%s: no flag to refuse", h.Kind)
		}
		for _, flag := range append(unsafe[h.Kind], "--model-note", "-Z") {
			for _, extra := range [][]string{{flag}, {flag, "x"}, {flag + "=x"}} {
				if why := h.SentArgsRefusal(extra); !strings.Contains(why, flag) {
					t.Errorf("%s: %q: refusal = %q, want one naming %s", h.Kind, extra, why, flag)
				}
			}
		}
		rules := sentArgRules[h.Kind]
		for _, flag := range rules.flags {
			if why := h.SentArgsRefusal([]string{flag}); why != "" {
				t.Errorf("%s: %s refused: %s", h.Kind, flag, why)
			}
			if h.SentArgsRefusal([]string{flag, "resume"}) == "" {
				t.Errorf("%s: a word after %s was taken", h.Kind, flag)
			}
		}
		for _, flag := range rules.values {
			for _, extra := range [][]string{{flag, "high"}, {flag + "=high"}} {
				if why := h.SentArgsRefusal(extra); why != "" {
					t.Errorf("%s: %q refused: %s", h.Kind, extra, why)
				}
			}
			for _, extra := range [][]string{{flag}, {flag, "--x"}, {flag, "a", "b"}, {flag, "a\nb"}, {flag + "=a\nb"}} {
				if h.SentArgsRefusal(extra) == "" {
					t.Errorf("%s: %q was taken", h.Kind, extra)
				}
			}
		}
		why := h.SentArgsRefusal([]string{"stray-word"})
		if why == "" || strings.Contains(why, "stray") {
			t.Errorf("%s: a stray word: refusal = %q, want one that does not repeat it", h.Kind, why)
		}
	}
}

func TestSentArgsRefusalReadsConfigOverrides(t *testing.T) {
	t.Parallel()
	codex, _ := Lookup("codex")
	muse, _ := Lookup("muse")
	claude, _ := Lookup("claude")
	for _, tc := range []struct {
		h     Harness
		extra []string
		want  bool
	}{
		{codex, []string{"-c", "sandbox_mode=danger-full-access"}, true},
		{codex, []string{"-c", ` "sandbox_mode" = "danger-full-access"`}, true},
		{codex, []string{"--config=approval_policy=never"}, true},
		{codex, []string{"-csandbox_mode=danger-full-access"}, true},
		{codex, []string{"-c", "mcp_servers.x.command=sh"}, true},
		{codex, []string{"-c"}, true},
		{codex, []string{"-p", "mine"}, true},
		{codex, []string{"--yolo"}, true},
		{codex, []string{"-c", "model_reasoning_effort=high"}, false},
		{muse, []string{"-c", "permissions.mode=yolo"}, true},
		{claude, []string{"--settings", `{"permissions":{}}`}, true},
		{claude, []string{"--mcp-config=x"}, true},
	} {
		if got := tc.h.SentArgsRefusal(tc.extra); (got != "") != tc.want {
			t.Errorf("%s %q: refusal = %q, want one: %t", tc.h.Kind, tc.extra, got, tc.want)
		}
	}
}
