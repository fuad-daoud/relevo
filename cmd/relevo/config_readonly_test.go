package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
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

// TestOneStoreFileIsNoStores pins that a root holding one of the two files, what
// a first start that was cut short can leave, has no stores to read yet, and that
// a verb that only reads says so and does not make the other file.
func TestOneStoreFileIsNoStores(t *testing.T) {
	for _, tc := range []struct {
		name   string
		absent func(dir string) string
	}{
		{"no private file", db.PrivatePath},
		{"no shared file", db.SharedPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(seedQueryRoot(t), "relevo")
			if !storesExist(root) {
				t.Fatal("storesExist = false with both files, want true")
			}
			absent := tc.absent(db.StoresDir(root))
			if err := os.Remove(absent); err != nil {
				t.Fatalf("remove: %v", err)
			}

			if storesExist(root) {
				t.Error("storesExist = true with one file, want false")
			}
			_, _, err := captureOutput(t, func() error { return run([]string{"db", "query", "SELECT 1"}) })
			ce := requireCLIError(t, err, codeRefused, "")
			if !strings.Contains(ce.Error(), "no relevo data") {
				t.Errorf("db query = %v, want it to say there is no relevo data", ce)
			}
			if fileExists(absent) {
				t.Errorf("db query made %s", filepath.Base(absent))
			}
		})
	}
}
