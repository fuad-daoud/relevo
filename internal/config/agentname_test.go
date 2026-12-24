package config

import (
	"errors"
	"strings"
	"testing"
)

// TestSafeAgentComponentRefusesEachRule pins the path rules one at a time, so
// removing one of them is a failing test rather than a rule that still happens
// to be caught by the directory check further along. A name that is not one
// plain component cannot be turned into a directory, whatever else refuses it.
func TestSafeAgentComponentRefusesEachRule(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		want string
	}{
		{"", "empty"},
		{".", "directory name"},
		{"..", "directory name"},
		{"a/b", "slash"},
		{`a\b`, "backslash"},
		{"a\x00b", "NUL"},
		{strings.Repeat("a", maxAgentComponent+1), "cap"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := SafeAgentComponent(tc.name)
			if err == nil {
				t.Fatalf("SafeAgentComponent(%q) accepted the name; want a refusal", tc.name)
			}
			if !errors.Is(err, ErrAgentPath) {
				t.Errorf("SafeAgentComponent(%q) = %v, want an ErrAgentPath", tc.name, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("SafeAgentComponent(%q) = %q, want it to say %q", tc.name, err, tc.want)
			}
		})
	}
}

// TestSafeAgentComponentAcceptsPlainNames is the other half: the rule refuses
// what is not one component, and accepts what is.
func TestSafeAgentComponentAcceptsPlainNames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"a", "my-agent", "PlanExecutor", "a-b_c.1", strings.Repeat("a", maxAgentComponent)} {
		if err := SafeAgentComponent(name); err != nil {
			t.Errorf("SafeAgentComponent(%q) = %v, want it accepted", name, err)
		}
	}
}
