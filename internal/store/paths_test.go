package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEnsureScratchDir pins that it makes an owner-only directory, leaves one
// that is there alone, and refuses a link planted where it belongs.
func TestEnsureScratchDir(t *testing.T) {
	s := newStore(t)
	for range 2 {
		if err := s.EnsureScratchDir(); err != nil {
			t.Fatalf("EnsureScratchDir: %v", err)
		}
		fi, err := os.Stat(s.ScratchWorktreeDir())
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("scratch dir = %v, %v; want a directory with mode 700", fi, err)
		}
	}

	if err := os.Remove(s.ScratchWorktreeDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), s.ScratchWorktreeDir()); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureScratchDir(); err == nil {
		t.Error("EnsureScratchDir on a symlink = nil error, want a refusal")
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
