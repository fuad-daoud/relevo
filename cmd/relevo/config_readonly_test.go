package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestConfigFilesPresentSkipsTheOwnersHooks pins which names send a read-only load
// to the files: one the import consumes does, the owner's directory of hook scripts
// beside them does not.
func TestConfigFilesPresentSkipsTheOwnersHooks(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "hooks", "state_changed.d"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if configFilesPresent(dir) {
		t.Error("configFilesPresent = true for a hooks directory alone, want false")
	}
	if err := os.WriteFile(filepath.Join(dir, "policy.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if !configFilesPresent(dir) {
		t.Error("configFilesPresent = false beside policy.json, want true")
	}
}
