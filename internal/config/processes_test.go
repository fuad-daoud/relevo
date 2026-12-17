package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// The child protocol turns the test binary into another relevo process on one
// database. A child opens it, reads what it will edit, says "ready" and then waits
// for its stdin to close, so a test can let several write over one another's read.
const (
	childModeEnv = "RELEVO_CONFIG_TEST_CHILD"
	childPathEnv = "RELEVO_CONFIG_TEST_CHILD_PATH"
	childArgEnv  = "RELEVO_CONFIG_TEST_CHILD_ARG"

	// childEdits stores the server document of childEditOf over the one it read.
	childEdits = "edits"
	// childDies writes newAccount and kills itself at the reading of the clock that
	// its argument counts to.
	childDies = "dies"
)

func runChild(mode string) int {
	if err := childWork(mode, os.Getenv(childArgEnv)); err != nil {
		fmt.Fprintln(os.Stderr, "child:", err)
		return 1
	}
	return 0
}

func childWork(mode, arg string) error {
	d, err := db.Open(os.Getenv(childPathEnv), db.Options{Machine: thisMachine})
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	s := Open(d).As("cli", mode)
	read, _, err := s.Body(Servers)
	if err != nil {
		return err
	}
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)

	switch mode {
	case childEdits:
		_, err = s.EditOf(Doc{Servers: read}).Put(Servers, []byte(childEditOf[arg]))
	case childDies:
		var at int
		if at, err = strconv.Atoi(arg); err == nil {
			_, err = s.WithClock(dyingClock(at)).Put(Accounts, []byte(newAccount))
		}
	}
	return err
}

// dyingClock kills this process at its n-th reading, as a power cut would: nothing
// is closed and nothing is rolled back.
func dyingClock(n int) func() time.Time {
	readings := 0
	return func() time.Time {
		if readings++; readings == n {
			if self, err := os.FindProcess(os.Getpid()); err == nil {
				_ = self.Kill()
			}
			select {}
		}
		return revAt
	}
}

type child struct {
	cmd    *exec.Cmd
	start  io.Closer
	errOut *bytes.Buffer
}

// startChild runs the test binary in mode and returns once it waits for its start.
func startChild(t *testing.T, mode, path, arg string) *child {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve the test binary: %v", err)
	}
	c := &child{cmd: exec.Command(self), errOut: &bytes.Buffer{}}
	c.cmd.Env = append(os.Environ(), childModeEnv+"="+mode, childPathEnv+"="+path, childArgEnv+"="+arg)
	c.cmd.Stderr = c.errOut
	if c.start, err = c.cmd.StdinPipe(); err != nil {
		t.Fatalf("child stdin: %v", err)
	}
	out, err := c.cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("child stdout: %v", err)
	}
	if err := c.cmd.Start(); err != nil {
		t.Fatalf("start the child: %v", err)
	}
	t.Cleanup(func() { _ = c.cmd.Process.Kill() })
	ready := make([]byte, len("ready\n"))
	if _, err := io.ReadFull(out, ready); err != nil || string(ready) != "ready\n" {
		t.Fatalf("the child never became ready: %q, %v, stderr %s", ready, err, c.errOut)
	}
	return c
}

func openStoreAt(t *testing.T, path string) *Store {
	t.Helper()
	d, err := db.Open(path, db.Options{Machine: thisMachine})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return Open(d)
}

const (
	heldServers = `{"a":{"url":"https://a:1","fingerprint":"sha256:aa"},` +
		`"b":{"url":"https://b:1","fingerprint":"sha256:bb"},"c":{"url":"https://c:1","fingerprint":"sha256:cc"}}`
	// editedServers is heldServers after every edit of childEditOf.
	editedServers = `{"a":{"url":"https://a:2","fingerprint":"sha256:aa"},` +
		`"b":{"url":"https://b:2","fingerprint":"sha256:bb"},"d":{"url":"https://d:1","fingerprint":"sha256:dd"}}`
)

// childEditOf is the whole section each child writes, with its one edit in it.
var childEditOf = map[string]string{
	"change a": `{"a":{"url":"https://a:2","fingerprint":"sha256:aa"},"b":{"url":"https://b:1","fingerprint":"sha256:bb"},"c":{"url":"https://c:1","fingerprint":"sha256:cc"}}`,
	"change b": `{"a":{"url":"https://a:1","fingerprint":"sha256:aa"},"b":{"url":"https://b:2","fingerprint":"sha256:bb"},"c":{"url":"https://c:1","fingerprint":"sha256:cc"}}`,
	"remove c": `{"a":{"url":"https://a:1","fingerprint":"sha256:aa"},"b":{"url":"https://b:1","fingerprint":"sha256:bb"}}`,
	"add d":    `{"a":{"url":"https://a:1","fingerprint":"sha256:aa"},"b":{"url":"https://b:1","fingerprint":"sha256:bb"},"c":{"url":"https://c:1","fingerprint":"sha256:cc"},"d":{"url":"https://d:1","fingerprint":"sha256:dd"}}`,
}

// TestTwoProcessesEditingDifferentItemsKeepBothEdits lets every child read the
// section before any of them writes it, which is how two commands typed at once
// meet.
func TestTwoProcessesEditingDifferentItemsKeepBothEdits(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "stores")
	s := openStoreAt(t, path)
	seedSections(t, s, map[Section]string{Servers: heldServers})

	children := map[string]*child{}
	for name := range childEditOf {
		children[name] = startChild(t, childEdits, path, name)
	}
	for _, c := range children {
		_ = c.start.Close()
	}
	for name, c := range children {
		if err := c.cmd.Wait(); err != nil {
			t.Fatalf("%s: %v, stderr %s", name, err, c.errOut)
		}
	}

	body, _, err := s.Body(Servers)
	if err != nil {
		t.Fatalf("Body: %v", err)
	}
	if !sameValue(body, json.RawMessage(editedServers)) {
		t.Errorf("servers = %s, want every edit in it: %s", body, editedServers)
	}
	if revs, err := s.Log(0); err != nil || len(revs) != 1+len(childEditOf) {
		t.Errorf("history = %d lines, %v, want one for the seed and one per edit", len(revs), err)
	}
}

const (
	oldAccount = `[{"name":"work","harness":"claude","groups":["old"],"config_dir":"/old"}]`
	newAccount = `[{"name":"work","harness":"claude","groups":["new"],"config_dir":"/new"}]`
)

// TestSharedValueAndOverrideChangeTogether kills a write that changes an item and
// this machine's override of it, at every reading of the clock it makes. One of
// them lies between the two rows.
func TestSharedValueAndOverrideChangeTogether(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "stores")
	s := openStoreAt(t, path)
	seedSections(t, s, map[Section]string{Accounts: oldAccount})

	kills := 0
	for at := 1; ; at++ {
		c := startChild(t, childDies, path, strconv.Itoa(at))
		_ = c.start.Close()
		err := c.cmd.Wait()
		if err == nil {
			break
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || c.errOut.Len() > 0 {
			t.Fatalf("the child failed instead of dying: %v, stderr %s", err, c.errOut)
		}
		kills++
		body, _, err := s.Body(Accounts)
		if err != nil {
			t.Fatalf("Body after a kill: %v", err)
		}
		if !sameValue(body, json.RawMessage(oldAccount)) {
			t.Fatalf("killed at reading %d: accounts = %s, want what was there before the write", at, body)
		}
		if revs, err := s.Log(0); err != nil || len(revs) != 1 {
			t.Fatalf("killed at reading %d: history = %d lines, %v, want the seed's alone", at, len(revs), err)
		}
	}
	// One reading dates each row and one the history line.
	if kills < 3 {
		t.Errorf("the write was killed %d times, want a kill before, between and after its rows", kills)
	}
	body, _, err := s.Body(Accounts)
	if err != nil || !sameValue(body, json.RawMessage(newAccount)) {
		t.Errorf("accounts = %s, %v, want both halves of the write", body, err)
	}
}
