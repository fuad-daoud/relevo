package text

import "testing"

func TestShellArg(t *testing.T) {
	t.Parallel()
	for arg, want := range map[string]string{
		"agents/my-agent": "agents/my-agent",
		"":                "''",
		"two words":       "'two words'",
		"$(date)":         "'$(date)'",
		"it's; rm":        `'it'\''s; rm'`,
	} {
		if got := ShellArg(arg); got != want {
			t.Errorf("ShellArg(%q) = %s, want %s", arg, got, want)
		}
	}
}
