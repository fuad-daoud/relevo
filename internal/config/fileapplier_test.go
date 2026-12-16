package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/harness"
)

// A memory applier standing in for the disk one: it records what it was asked
// to write so a test can see the hash-guarded rule without touching a
// filesystem, and it can be handed a hand-edited file to report as kept.
type memApplier struct {
	root   string
	files  map[string][]byte
	writes int
}

func newMemApplier(root string) *memApplier {
	return &memApplier{root: root, files: map[string][]byte{}}
}

// AgentFilePath answers for a harness kind's own home, computed here out of the
// kind and the agent name.
func (m *memApplier) AgentFilePath(kind, agent string) (string, error) {
	if _, ok := harness.Lookup(kind); !ok {
		return "", fmt.Errorf("agents: %q is not a harness kind: %w", kind, ErrAgentPath)
	}
	if err := SafeAgentComponent(agent); err != nil {
		return "", err
	}
	return filepath.Join(m.root, kind, agent+".md"), nil
}

func (m *memApplier) ReadAgentFile(path string) ([]byte, bool, error) {
	data, ok := m.files[path]
	return data, ok, nil
}

func (m *memApplier) WriteAgentFile(path string, data []byte) (bool, error) {
	m.writes++
	m.files[path] = append([]byte(nil), data...)
	return true, nil
}

// diskApplier is a FileApplier over a real temporary root, for a test whose
// assertions read the disk rather than the applier's own record: the drift
// report is one of those, so a memApplier would let it pass without the write
// having landed anywhere.
type diskApplier struct{ root string }

func (a diskApplier) AgentFilePath(kind, agent string) (string, error) {
	if _, ok := harness.Lookup(kind); !ok {
		return "", fmt.Errorf("agents: %q is not a harness kind: %w", kind, ErrAgentPath)
	}
	if err := SafeAgentComponent(agent); err != nil {
		return "", err
	}
	return filepath.Join(a.root, kind, agent+".md"), nil
}

func (a diskApplier) ReadAgentFile(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func (a diskApplier) WriteAgentFile(path string, data []byte) (bool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return false, err
	}
	return true, nil
}

// boundStore is one store with a memory applier bound the way internal/relevo
// binds the real one.
func boundStore(t *testing.T) (*Store, *memApplier) {
	t.Helper()
	applier := newMemApplier(t.TempDir())
	return openStore(t).WithFiles(applier), applier
}
