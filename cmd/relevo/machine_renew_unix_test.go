//go:build unix

package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMachineRenewStopsTheDaemon has another process that is the daemon by its lock, its record
// and its command line. The verb finds it, stops it and only then replaces the stores.
func TestMachineRenewStopsTheDaemon(t *testing.T) {
	root, was := renewable(t, nil)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	daemon := exec.Command(exe, "daemon")
	daemon.Env = append(os.Environ(), cmdTestDaemonHelperEnv+"="+daemonHolds)
	daemon.Stderr = os.Stderr
	out, err := daemon.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	t.Cleanup(func() { _ = daemon.Process.Kill() })
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("the daemon said %q, %v", line, err)
	}
	go func() { ended <- daemon.Wait() }()

	// Without --yes nothing is wrong, and the daemon runs on.
	_, _, err = captureOutput(t, func() error { return run([]string{"machine", "renew"}) })
	_ = requireCLIError(t, err, codeRefused, "relevo machine renew --yes")
	select {
	case err := <-ended:
		t.Fatalf("a refusal ended the daemon: %v", err)
	default:
	}

	_, stderr, err := captureOutput(t, func() error { return run([]string{"machine", "renew", "--yes"}) })
	if err != nil || machineNow(t, root) == was.ID {
		t.Fatalf("renew = %v, and the machine is %s", err, machineNow(t, root))
	}
	if !strings.Contains(string(stderr), "the daemon was stopped") {
		t.Errorf("it does not say that it stopped the daemon: %s", stderr)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("the daemon ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the daemon runs on")
	}
	if left, err := filepath.Glob(filepath.Join(root, ".stores.renewed-*")); err != nil || len(left) != 1 {
		t.Errorf("set aside: %v, %v", left, err)
	}
}
