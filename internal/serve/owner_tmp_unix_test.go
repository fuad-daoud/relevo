//go:build unix

package serve

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEnsureTmpLinkRefusesForeignOwnedLink pins the link's ownership check
// through a direct call: a link another uid owns is refused untouched, even
// when it already points at the target. The fake euid stands in for a user
// the link does not belong to, so the test needs no root.
func TestEnsureTmpLinkRefusesForeignOwnedLink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	const foreign = 4294967294
	if err := ensureTmpLink(link, target, foreign); err == nil {
		t.Fatal("ensureTmpLink accepted a foreign-owned link")
	} else if !strings.Contains(err.Error(), link) {
		t.Errorf("refusal = %q, want it to name the planted link", err)
	}
	if got, err := os.Readlink(link); err != nil || got != target {
		t.Errorf("the refused link now points at %q (%v), want it left alone", got, err)
	}
}
