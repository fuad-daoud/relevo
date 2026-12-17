package db_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// The child protocol turns the test binary into another relevo process on one
// database. A child says "ready" and then waits for its stdin to close, so a
// test can start several at one instant.
const (
	childModeEnv = "RELEVO_DB_TEST_CHILD"
	childPathEnv = "RELEVO_DB_TEST_CHILD_PATH"
	// childLagEnv is how far behind the real time a child's wall clock runs.
	childLagEnv = "RELEVO_DB_TEST_CHILD_LAG"

	// childCounts adds one to counterKey childTxs times, then prints its longest
	// wait in milliseconds. It fails when SQLite's write lock was ever taken on
	// its turn.
	childCounts = "counts"
	// childPairs writes one number into both pair keys, over and over, until it
	// is killed.
	childPairs = "pairs"
	// childStamps issues childTxs stamps, one transaction each, and prints them
	// in the order it got them.
	childStamps = "stamps"
	// childOpens opens the folder as a machine of its own, reads a table of each
	// file and leaves.
	childOpens = "opens"
	// childSettings changes childTxs settings of its own as appenders' one machine, one
	// transaction each.
	childSettings = "settings"

	childTxs   = 200
	counterKey = "counter"
	appenders  = "machine-1"
	pairKeyA   = "pair.a"
	pairKeyB   = "pair.b"
)

func runChild(mode string) int {
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
	firstBusy := func() error { return nil }
	if mode == childCounts {
		firstBusy = db.RefuseToWaitAtBegin()
	}
	o := db.Options{}
	switch mode {
	case childOpens:
		o.Machine = "machine-" + strconv.Itoa(os.Getpid())
	case childSettings:
		o.Machine = appenders
	}
	d, err := db.Open(os.Getenv(childPathEnv), o)
	if err != nil {
		fmt.Fprintln(os.Stderr, "child open:", err)
		return 1
	}
	defer func() { _ = d.Close() }()

	switch mode {
	case childCounts:
		longest, err := countUp(d, childTxs)
		if err != nil {
			fmt.Fprintln(os.Stderr, "child count:", err)
			return 1
		}
		if err := firstBusy(); err != nil {
			fmt.Fprintln(os.Stderr, "child count: another process was writing during this one's turn:", err)
			return 1
		}
		fmt.Println(longest.Milliseconds())
	case childStamps:
		if err := printStamps(d, childTxs); err != nil {
			fmt.Fprintln(os.Stderr, "child stamp:", err)
			return 1
		}
	case childSettings:
		for n := range childTxs {
			err := d.Tx(func(tx *db.Tx) error {
				return tx.SettingPut(db.Setting{Key: fmt.Sprintf("k/%d/%d", os.Getpid(), n), Value: []byte(`1`), Machine: appenders})
			})
			if err != nil {
				fmt.Fprintln(os.Stderr, "child setting:", err)
				return 1
			}
		}
	case childOpens:
		_, listErr := d.InstallationList()
		_, _, secretErr := d.SecretGet("none")
		if err := errors.Join(listErr, secretErr); err != nil {
			fmt.Fprintln(os.Stderr, "child read:", err)
			return 1
		}
	case childPairs:
		for n := 1; ; n++ {
			if err := putPair(d, n); err != nil {
				fmt.Fprintln(os.Stderr, "child pair:", err)
				return 1
			}
		}
	}
	return 0
}

// countUp adds one to the counter row n times, one transaction each, and returns
// the longest of them.
func countUp(d *db.DB, n int) (time.Duration, error) {
	var longest time.Duration
	for range n {
		start := time.Now()
		err := d.Private().Tx(func(tx *db.Tx) error {
			have, _, err := readInt(tx, counterKey)
			if err != nil {
				return err
			}
			return tx.KVPut(counterKey, []byte(strconv.Itoa(have+1)))
		})
		if err != nil {
			return longest, err
		}
		longest = max(longest, time.Since(start))
	}
	return longest, nil
}

func putPair(d *db.DB, n int) error {
	value := []byte(strconv.Itoa(n))
	return d.Private().Tx(func(tx *db.Tx) error {
		if err := tx.KVPut(pairKeyA, value); err != nil {
			return err
		}
		return tx.KVPut(pairKeyB, value)
	})
}

func readInt(kv interface {
	KVGet(key string) ([]byte, bool, error)
}, key string) (int, bool, error) {
	body, ok, err := kv.KVGet(key)
	if err != nil || !ok {
		return 0, ok, err
	}
	n, err := strconv.Atoi(string(body))
	return n, true, err
}

// child is one running copy of the test binary.
type child struct {
	cmd    *exec.Cmd
	start  io.Closer
	out    *bytes.Buffer
	errOut *bytes.Buffer
	// wait returns the child's exit once everything it printed is in out.
	wait func() error
}

// startChild runs the test binary in mode on path and returns once it waits for
// its start.
func startChild(t *testing.T, mode, path string) *child {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve the test binary: %v", err)
	}
	c := &child{cmd: exec.Command(self), out: &bytes.Buffer{}, errOut: &bytes.Buffer{}}
	c.cmd.Env = append(os.Environ(), childModeEnv+"="+mode, childPathEnv+"="+path)
	in, err := c.cmd.StdinPipe()
	if err != nil {
		t.Fatalf("child stdin: %v", err)
	}
	c.start = in
	out, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("child stdout: %v", err)
	}
	c.cmd.Stdout, c.cmd.Stderr = outW, c.errOut
	if err := c.cmd.Start(); err != nil {
		t.Fatalf("start the child: %v", err)
	}
	_ = outW.Close()
	t.Cleanup(func() { _ = c.cmd.Process.Kill(); _ = out.Close() })

	ready := make([]byte, len("ready\n"))
	if _, err := io.ReadFull(out, ready); err != nil || string(ready) != "ready\n" {
		t.Fatalf("the child never became ready: %q, %v, stderr %s", ready, err, c.errOut)
	}
	read := make(chan struct{})
	go func() {
		defer close(read)
		_, _ = io.Copy(c.out, out)
	}()
	c.wait = func() error {
		<-read
		return c.cmd.Wait()
	}
	return c
}

// TestAFreshFolderIsMadeOnce pins that processes which all find no folder make it
// exactly once. The one that makes the shared database writes its own name into
// it, so a second creation is a second name, or an error where it meets the tables
// that are there. Each of them can use both files the moment its open returns.
func TestAFreshFolderIsMadeOnce(t *testing.T) {
	const processes, rounds = 8, 5
	for range rounds {
		path := filepath.Join(t.TempDir(), "stores")
		children := make([]*child, processes)
		for i := range children {
			children[i] = startChild(t, childOpens, path)
		}
		for _, c := range children {
			_ = c.start.Close()
		}
		for i, c := range children {
			if err := c.wait(); err != nil {
				t.Errorf("process %d: %v: %s", i, err, c.errOut)
			}
		}
		d, err := db.Open(path, db.Options{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		made, err := d.InstallationList()
		if err != nil || len(made) != 1 {
			t.Errorf("the folder was made by %v, %v, want one process", made, err)
		}
		if err := d.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
		left, err := os.ReadDir(path)
		if err != nil {
			t.Fatalf("read the folder: %v", err)
		}
		for _, e := range left {
			if !strings.HasPrefix(e.Name(), "shared.db") && !strings.HasPrefix(e.Name(), "private.db") {
				t.Errorf("the folder holds %s, want the two databases and their files", e.Name())
			}
		}
	}
}

// TestEightProcessesWriteAtOnce pins the write queue across processes: eight of
// them open one file that does not exist yet and each commit two hundred times
// to one row. Nothing is lost, nobody is refused and nobody starves, and SQLite's
// own write lock is always free for the one whose turn it is.
func TestEightProcessesWriteAtOnce(t *testing.T) {
	const processes = 8
	path := filepath.Join(t.TempDir(), "stores")
	children := make([]*child, processes)
	for i := range children {
		children[i] = startChild(t, childCounts, path)
	}
	for _, c := range children {
		_ = c.start.Close()
	}
	for i, c := range children {
		if err := c.wait(); err != nil {
			t.Errorf("process %d: %v: %s", i, err, c.errOut)
		}
	}
	if t.Failed() {
		return
	}

	d, err := db.Open(path, db.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	got, _, err := readInt(d, counterKey)
	if err != nil {
		t.Fatalf("read the counter: %v", err)
	}
	if want := processes * childTxs; got != want {
		t.Errorf("counter = %d, want %d: a transaction was lost", got, want)
	}
	for i, c := range children {
		ms, err := strconv.Atoi(strings.TrimSpace(c.out.String()))
		if err != nil {
			t.Fatalf("process %d printed %q: %v", i, c.out, err)
		}
		if ms > 5000 {
			t.Errorf("process %d waited %d ms for one transaction, want at most 5000", i, ms)
		}
	}
}

// TestReaderSeesNoHalfTransaction reads two rows another process always writes
// together, while it writes and again after it was killed somewhere inside a
// transaction: the two never differ.
func TestReaderSeesNoHalfTransaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stores")
	d, err := db.Open(path, db.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := putPair(d, 0); err != nil {
		t.Fatalf("first pair: %v", err)
	}

	c := startChild(t, childPairs, path)
	_ = c.start.Close()
	deadline := time.Now().Add(30 * time.Second)
	seen := map[string]bool{}
	for len(seen) < 50 && time.Now().Before(deadline) {
		seen[requireWholePair(t, d)] = true
	}
	if len(seen) < 50 {
		t.Fatalf("saw %d different pairs while the writer ran, want 50: %s", len(seen), c.errOut)
	}

	_ = c.cmd.Process.Kill()
	_ = c.wait()
	requireWholePair(t, d)
	// The kernel freed the dead writer's turn, so the next write goes through.
	if err := putPair(d, -1); err != nil {
		t.Fatalf("write after the writer was killed: %v", err)
	}
	if got := requireWholePair(t, d); got != "-1" {
		t.Errorf("pair = %s, want -1", got)
	}
}

// requireWholePair reads both rows in one statement and returns their value.
func requireWholePair(t *testing.T, d *db.DB) string {
	t.Helper()
	var values []string
	err := d.Private().QueryReadOnly(t.Context(), `SELECT value_json FROM kv WHERE key IN ('`+pairKeyA+`', '`+pairKeyB+`')`,
		func(_ []string, row []any) error {
			values = append(values, fmt.Sprint(row[0]))
			return nil
		})
	if err != nil {
		t.Fatalf("read the pair: %v", err)
	}
	if len(values) != 2 || values[0] != values[1] {
		t.Fatalf("the pair reads %v, want one value twice: half a transaction is visible", values)
	}
	return values[0]
}

// TestAppendFromEightProcessesHasNoGap lets eight processes change settings at once, in a
// folder where none has a list or even a key yet. There is one list with one opening, its
// numbers have no gap, every hash follows the one before it and every change is in it
// once.
func TestAppendFromEightProcessesHasNoGap(t *testing.T) {
	const processes = 8
	path := filepath.Join(t.TempDir(), "stores")
	children := make([]*child, processes)
	for i := range children {
		children[i] = startChild(t, childSettings, path)
	}
	for _, c := range children {
		_ = c.start.Close()
	}
	for i, c := range children {
		if err := c.wait(); err != nil {
			t.Fatalf("process %d: %v: %s", i, err, c.errOut)
		}
	}
	d, err := db.Open(path, db.Options{Machine: appenders})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	heads, err := d.ListHeads()
	if err != nil || len(heads) != 1 {
		t.Fatalf("lists = %+v, %v, want one", heads, err)
	}
	seen := map[string]int{}
	for _, e := range dbtest.Entries(t, d) {
		seen[string(e.Kind)+" "+e.Key]++
	}
	if len(seen) != processes*childTxs+1 || seen["machine "+appenders] != 1 {
		t.Errorf("the list tells of %d things and %d times of its machine, want %d and 1", len(seen), seen["machine "+appenders], processes*childTxs+1)
	}
	for key, n := range seen {
		if n != 1 {
			t.Errorf("%s has %d entries, want 1", key, n)
		}
	}
}
