package relevo

import (
	"os"
	"path/filepath"
	"testing"
)

// TestAgentApplierRefusesASymlinkedDefinition pins that a definition path
// that is a symlink is neither read nor written through, so an arriving item
// cannot replace the file the link names.
func TestAgentApplierRefusesASymlinkedDefinition(t *testing.T) {
	t.Parallel()
	a := AgentFileApplier()
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("do not touch\n"), 0o644); err != nil {
		t.Fatalf("write the outside file: %v", err)
	}
	link := filepath.Join(t.TempDir(), "agents", "linked.md")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, _, err := a.ReadAgentFile(link); err == nil {
		t.Error("ReadAgentFile followed the symlink; want a refusal")
	}
	if _, err := a.WriteAgentFile(link, []byte("replaced\n")); err == nil {
		t.Error("WriteAgentFile followed the symlink; want a refusal")
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "do not touch\n" {
		t.Errorf("the file the link named = %q, %v; want it untouched", data, err)
	}
}

// TestAgentApplierLeavesNoTempFile pins the write: the definition lands whole and
// readable in its own directory, and nothing else does.
func TestAgentApplierLeavesNoTempFile(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "agents")
	path := filepath.Join(dir, "a.md")
	if wrote, err := AgentFileApplier().WriteAgentFile(path, []byte("x\n")); err != nil || !wrote {
		t.Fatalf("WriteAgentFile = %v, %v", wrote, err)
	}
	wantFile(t, path, "x\n", false)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("directory holds %v, want only the target", entries)
	}
}
