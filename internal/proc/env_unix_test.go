//go:build unix

package proc

import (
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/spawn"
)

// TestSpawnEnvAppliesTmpDirDefaults pins that the runner's directory reaches
// the child through spawnEnv, that it is the only copy of each name, and that
// an inherited value and a spec entry each keep their own.
func TestSpawnEnvAppliesTmpDirDefaults(t *testing.T) {
	got := spawnEnv([]string{"HOME=/root", "TMPDIR=", "KEEP=/user/tmp"}, []string{"GOTMPDIR=/spec/gotmp"},
		nil, "", "/state/tmp")

	want := []string{"TMPDIR=/state/tmp", "GOTMPDIR=/spec/gotmp", "KEEP=/user/tmp"}
	for _, w := range want {
		if count := countEnvName(got, w); count != 1 {
			t.Errorf("%q appears %d times in %v; want exactly one", w, count, got)
		}
	}
	if countEnvName(got, "TMPDIR=") != 0 {
		t.Errorf("the empty inherited TMPDIR survived beside the default: %v", got)
	}
	if !slices.Contains(got, "HOME=/root") {
		t.Errorf("spawnEnv dropped an unrelated parent entry: %v", got)
	}
}

// countEnvName counts the entries equal to want.
func countEnvName(env []string, want string) int {
	n := 0
	for _, e := range env {
		if e == want {
			n++
		}
	}
	return n
}

// TestSpawnEnvDropsAParentsToken: a process started without one of its own would be found
// for its parent's start. The supervisor drops it for the child, so the child cannot show
// that it was there.
func TestSpawnEnvDropsAParentsToken(t *testing.T) {
	for _, e := range spawnEnv([]string{"A=1", spawn.TokenEnv + "=of-a-parent"}, nil, nil, "", "") {
		if strings.HasPrefix(e, spawn.TokenEnv) {
			t.Errorf("the environment has %q", e)
		}
	}
}
