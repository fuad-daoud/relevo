//go:build unix

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
// process holds exactly one descriptor on relevo.db and rt.DB is that handle.
func TestDaemonRuntimeOpensTheDatabaseOnce(t *testing.T) {
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("no /proc: the daemon's descriptors cannot be inspected")
	}
	daemonHelperEnv(t)

	report := runDaemonHelperChild(t)
	if report.Newer {
		t.Fatalf("the child opened a newer schema: %+v", report)
	}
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
		t.Errorf("the daemon process holds %d descriptors on relevo.db, want exactly 1", report.DBFDs)
	}
}

// TestDaemonRunsOnANewerSchema pins that a database a newer relevo wrote builds
// the daemon runtime with no error, and that the daemon's own ingest is paused
// (rt.DB nil).
func TestDaemonRunsOnANewerSchema(t *testing.T) {
	root := daemonHelperEnv(t)
	seedNewerSchema(t, filepath.Join(root, "relevo", "relevo.db"))

	report := runDaemonHelperChild(t)
	if !report.Newer {
		t.Fatalf("the child did not see a newer schema: %+v", report)
	}
	if report.RTDBSet {
		t.Error("rt.DB is set on a newer schema: the daemon's own ingest must be paused")
	}
	if !report.StoreIsOwner {
		t.Error("the daemon's store does not read the newer database through its one handle")
	}
	if _, err := os.Stat("/proc/self/fd"); err == nil && report.DBFDs != 1 {
		t.Errorf("the daemon process holds %d descriptors on relevo.db, want exactly 1", report.DBFDs)
	}
}

// TestAVerbRefusesANewerSchema pins that a verb names the newer database instead
// of reading it with statements that may not fit.
func TestAVerbRefusesANewerSchema(t *testing.T) {
	root := daemonHelperEnv(t)
	seedNewerSchema(t, filepath.Join(root, "relevo", "relevo.db"))
	_, _, err := captureOutput(t, func() error { return run([]string{"unbind", "--name", "x"}) })
	if err == nil || !strings.Contains(err.Error(), "newer") {
		t.Errorf("a verb on a newer schema = %v, want a refusal that names it", err)
	}
}

// seedNewerSchema writes a schema_version row above every embedded migration:
// the file an older relevo must never write.
func seedNewerSchema(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	sqlDB := dbtest.RawOpen(t, path)

	if _, err := sqlDB.Exec(`CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at TEXT)`); err != nil {
		t.Fatalf("create schema_version: %v", err)
	}
	if _, err := sqlDB.Exec(`INSERT INTO schema_version (version, applied_at) VALUES (999, '2026-01-01T00:00:00.000Z')`); err != nil {
		t.Fatalf("insert version 999: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}
