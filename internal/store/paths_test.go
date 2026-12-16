package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEnsureScratchDirChownsThroughCallback pins that EnsureScratchDir creates
// .worktrees/.scratch and hands exactly that directory to the tenant chown
// callback, and that it does not chown again when the directory already exists.
// The callback is the seam a user-mode server uses; a none-mode store has none.
func TestEnsureScratchDirChownsThroughCallback(t *testing.T) {
	s := newStore(t)
	var got []string
	s.SetTenantChown(func(path string) error {
		got = append(got, path)
		return nil
	})

	if err := s.EnsureScratchDir(); err != nil {
		t.Fatalf("EnsureScratchDir: %v", err)
	}
	if fi, err := os.Stat(s.ScratchWorktreeDir()); err != nil || !fi.IsDir() {
		t.Fatalf("scratch dir not created: %v", err)
	}
	if len(got) != 1 || got[0] != s.ScratchWorktreeDir() {
		t.Fatalf("chown callback got %v, want [%s]", got, s.ScratchWorktreeDir())
	}

	if err := s.EnsureScratchDir(); err != nil {
		t.Fatalf("EnsureScratchDir again: %v", err)
	}
	if len(got) != 1 {
		t.Errorf("second EnsureScratchDir chowned again: %v", got)
	}
}

// TestEnsureOutDirChownsThroughCallback pins the same rule for out/: the
// created directory is handed to the callback, and a pre-existing one is not.
func TestEnsureOutDirChownsThroughCallback(t *testing.T) {
	s := newStore(t)
	var got []string
	s.SetTenantChown(func(path string) error {
		got = append(got, path)
		return nil
	})

	if err := s.EnsureOutDir("api"); err != nil {
		t.Fatalf("EnsureOutDir: %v", err)
	}
	if len(got) != 1 || got[0] != s.OutDir("api") {
		t.Fatalf("chown callback got %v, want [%s]", got, s.OutDir("api"))
	}
	if err := s.EnsureOutDir("api"); err != nil {
		t.Fatalf("EnsureOutDir again: %v", err)
	}
	if len(got) != 1 {
		t.Errorf("second EnsureOutDir chowned again: %v", got)
	}
}

func TestGitShimDirIsUnderTheRootAndStable(t *testing.T) {
	root := t.TempDir()
	s := storeAt(t, root)
	got := s.GitShimDir()
	if rel, err := filepath.Rel(root, got); err != nil || strings.HasPrefix(rel, "..") || rel == "." {
		t.Errorf("GitShimDir = %q, want a path under %q", got, root)
	}
	if again := s.GitShimDir(); again != got {
		t.Errorf("GitShimDir changed between calls: %q then %q", got, again)
	}
}

// TestGitShimDirIsOutsideBindingNamespace pins that the shim directory's name
// is not a valid binding name, so no binding can share its directory.
func TestGitShimDirIsOutsideBindingNamespace(t *testing.T) {
	s := newStore(t)
	if err := ValidName(filepath.Base(s.GitShimDir())); err == nil {
		t.Fatalf("GitShimDir base %q is a valid binding name", filepath.Base(s.GitShimDir()))
	}
}

func TestRoundOfFile(t *testing.T) {
	tests := []struct {
		name      string
		filename  string
		wantRound int
		wantOk    bool
	}{
		{"plan suffix", "001-plan.md", 1, true},
		{"report suffix", "002-report.md", 2, true},
		{"question suffix", "003-question.md", 3, true},
		{"diff suffix", "004-diff.patch", 4, true},
		{"custom text suffix", "005-custom.txt", 5, true},
		{"archive suffix", "010-backup.patch", 10, true},
		{"single digit round", "1-plan.md", 1, true},
		{"large round number", "999-report.md", 999, true},
		{"multiple hyphens in filename", "002-extra-long-name.md", 2, true},
		{"four digit round", "1000-future.artifact", 1000, true},

		{"bind.json", "bind.json", 0, false},
		{"log.jsonl", "log.jsonl", 0, false},
		{"hidden worktrees", ".worktrees", 0, false},
		{"hidden archive", ".archive", 0, false},
		{"lock file", ".lock", 0, false},
		{"empty string", "", 0, false},

		{"no number before hyphen", "-plan.md", 0, false},
		{"no suffix after hyphen", "001-", 0, false},
		{"no hyphen", "001", 0, false},
		{"alphabetic prefix", "abc-plan.md", 0, false},
		{"alphanumeric prefix", "01a-plan.md", 0, false},
		{"plus prefix", "+01-plan.md", 0, false},
		{"minus prefix", "-01-plan.md", 0, false},
		{"round zero", "000-plan.md", 0, false},
		{"round single zero", "0-plan.md", 0, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotRound, gotOk := roundOfFile(tc.filename)
			if gotOk != tc.wantOk || gotRound != tc.wantRound {
				t.Errorf("roundOfFile(%q) = (%d, %v), want (%d, %v)",
					tc.filename, gotRound, gotOk, tc.wantRound, tc.wantOk)
			}
		})
	}
}
