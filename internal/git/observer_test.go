package git

import (
	"context"
	"testing"
)

// TestTheObserverSeesEveryChild pins the seam other packages' tests watch git
// through. It is not parallel: the observer is the whole package's.
func TestTheObserverSeesEveryChild(t *testing.T) {
	seen := 0
	SetObserver(func() { seen++ })
	t.Cleanup(func() { SetObserver(nil) })
	c := NewClient("git", 0, 0)
	if _, err := c.HeadCommit(context.Background(), t.TempDir()); err == nil {
		t.Fatal("HeadCommit outside a repository = nil, want git's error")
	}
	if seen == 0 {
		t.Error("git ran unseen")
	}
}
