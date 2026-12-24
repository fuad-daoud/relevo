package relevo

import (
	"os"
	"path/filepath"
	"testing"
)

// A link inside the round's own directory is refused by the call that writes.
func TestWriteNewFileFollowsNoLink(t *testing.T) {
	outside, dir := t.TempDir(), t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err := os.Symlink(outside, filepath.Join(dir, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "made"), filepath.Join(dir, "file")); err != nil {
		t.Fatal(err)
	}
	// One that stays inside would replace another file of the round.
	inside := filepath.Join(dir, "other")
	if err := os.WriteFile(inside, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", filepath.Join(dir, "inner")); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"sub/x", "file", "inner"} {
		if err := WriteNewFile(root, rel, []byte("x")); err == nil {
			t.Errorf("%s was written through a link", rel)
		}
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Errorf("outside holds %v", left)
	}
	if got, _ := os.ReadFile(inside); string(got) != "kept" {
		t.Errorf("the other file holds %q", got)
	}
}
