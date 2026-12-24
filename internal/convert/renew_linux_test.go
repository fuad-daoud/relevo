package convert

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestARenewalLeavesNobodyInTheOldStores has another process that has the stores open. The
// daemon is stopped, and anything else is named before the daemon is.
func TestARenewalLeavesNobodyInTheOldStores(t *testing.T) {
	t.Parallel()
	root := usedRoot(t)
	was := identity(t, root)
	daemon := startChild(t, "user", root, "daemon")
	session := startChild(t, "user", root, "mcp")
	r := anything
	r.DaemonPID, r.DaemonStarted = daemon.cmd.Process.Pid, daemon.started
	_, err := Renew(context.Background(), quick(root), r)
	if !errors.Is(err, ErrNotNow) || !strings.Contains(err.Error(), fmt.Sprintf("kill %d (it is ", session.cmd.Process.Pid)) {
		t.Fatalf("Renew = %v, want the session named", err)
	}
	if !daemon.alive() || !session.alive() || identity(t, root) != was || len(asideFolders(t, root)) != 0 {
		t.Fatal("a refusal changed something")
	}
	must(t, session.in.Close())
	session.ended(t)
	done, err := Renew(context.Background(), quick(root), r)
	must(t, err)
	if said := daemon.ended(t); !strings.Contains(said, "asked") {
		t.Errorf("the daemon said %q", said)
	}
	requireAside(t, done.Folder, was.ID)
}
