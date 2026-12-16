//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// runDaemonHelperChild re-execs the test binary as the daemon-runtime child and
// returns its report. The child answers in TestMain before any isolation, so it
// keeps this test's state root.
func runDaemonHelperChild(t *testing.T) daemonHelperReport {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), cmdTestDaemonHelperEnv+"=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("daemon helper child: %v: %s", err, out)
	}
	var report daemonHelperReport
	if uerr := json.Unmarshal(out, &report); uerr != nil {
		t.Fatalf("unmarshal daemon helper report %q: %v", out, uerr)
	}
	return report
}

// daemonHelperEnv points the child's roots at a fresh directory and returns it.
func daemonHelperEnv(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("HOME", root)
	return root
}

// TestDaemonRuntimeOpensTheDatabaseOnce pins the daemon's one handle: the
// runtime's store borrows the handle the daemon opened, so the daemon
// process holds exactly one descriptor on shared.db and rt.DB is that handle.
func TestDaemonRuntimeOpensTheDatabaseOnce(t *testing.T) {
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("no /proc: the daemon's descriptors cannot be inspected")
	}
	daemonHelperEnv(t)

	report := runDaemonHelperChild(t)
	if !report.RTDBSet {
		t.Error("rt.DB is nil: the daemon's own ingest is not on its one handle")
	}
	if !report.SameStore {
		t.Error("rt.Store.DB() != rt.DB: the runtime's store did not borrow the daemon's handle")
	}
	if !report.StoreIsOwner {
		t.Error("rt.Store.DB() is not the handle the daemon opened: a second handle was opened")
	}
	if report.DBFDs != 1 {
		t.Errorf("the daemon process holds %d descriptors on shared.db, want exactly 1", report.DBFDs)
	}
}

// TestNothingStartsOnANewerFormat pins that neither the daemon nor a verb starts on
// a database a newer relevo made, that each says so, and that neither leaves a
// trace: a daemon that took its lock first would keep the newer one out.
func TestNothingStartsOnANewerFormat(t *testing.T) {
	root := filepath.Join(daemonHelperEnv(t), "relevo")
	d, err := openDBDirect(root)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	raw := dbtest.RawOpen(t, db.SharedPath(db.StoresDir(root)))
	if _, err := raw.Exec(fmt.Sprintf("PRAGMA user_version = %d", db.Format+1)); err != nil {
		t.Fatalf("raise the format: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if _, err := openDaemonHandles(""); !errors.Is(err, db.ErrNewerFormat) {
		t.Errorf("the daemon = %v, want ErrNewerFormat", err)
	}
	if fileExists(filepath.Join(root, ".daemon.lock")) {
		t.Error("the refused start made the daemon's lock file")
	}
	for _, args := range [][]string{{"unbind", "--name", "x"}, {"db", "query", "SELECT 1"}} {
		if _, _, err := captureOutput(t, func() error { return run(args) }); err == nil || !strings.Contains(err.Error(), "newer relevo") {
			t.Errorf("%v = %v, want a refusal that names the newer relevo", args, err)
		}
	}
}
