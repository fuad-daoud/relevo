package convert

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/flock"
)

// What this test binary is when it is started as another process. childEnv names the part
// and childRoot the state root it plays it on.
const (
	childEnv  = "RELEVO_CONVERT_TEST_CHILD"
	childRoot = "RELEVO_CONVERT_TEST_ROOT"
	// childAt is at which point, counted from 0, a converting child kills itself.
	childAt = "RELEVO_CONVERT_TEST_KILL_AT"
)

// playChild runs the part a test started this process for, and reports false in the tests'
// own process.
func playChild() (code int, played bool) {
	// The tests run beside the services of whoever runs them.
	systemctl = func(_ context.Context, args ...string) (string, error) {
		return "", fmt.Errorf("a test asked systemctl to %v", args)
	}
	root := os.Getenv(childRoot)
	var err error
	switch os.Getenv(childEnv) {
	case "":
		return 0, false
	case "converter":
		err = childConverts(root)
	case "renewer":
		err = childRenews(root)
	case "user":
		err = childUses(root)
	case "old", "upgraded":
		err = childIsOld(root, 0)
	case "stubborn":
		signal.Ignore(syscall.SIGTERM)
		err = childIsOld(root, 0)
	case "late":
		err = childIsOld(root, 2*time.Second)
	case "idle":
		err = untilAsked()
	case "engine":
		err = childLocksTheDatabases(root)
	case "harness":
		err = childStartsAnother()
	default:
		err = errors.New("no such part")
	}
	if err != nil {
		fmt.Println("failed:", err)
		return 1, true
	}
	return 0, true
}

// childConverts converts root and prints each point it comes to. It kills itself at one
// when told to, as nothing else would be sure to die exactly there.
func childConverts(root string) error {
	last, _ := strconv.Atoi(os.Getenv(childAt))
	if os.Getenv(childAt) == "" {
		last = -1
	}
	n := 0
	at := make(chan string)
	told := make(chan struct{})
	go func() { // the points come from several goroutines, and are counted in one
		for point := range at {
			if n == last {
				if self, err := os.FindProcess(os.Getpid()); err == nil {
					_ = self.Kill()
				}
				select {}
			}
			fmt.Println("point", point)
			n++
			told <- struct{}{}
		}
	}()
	point := func(name string) { at <- name; <-told }
	filestore.Step = func(name string) { point("files: " + name) }
	rep, err := Run(context.Background(), Options{Root: root,
		Step:     func(name string) error { point("step: " + name); return nil },
		Progress: func(doing string) { point("progress: " + strings.Fields(doing)[0]) }})
	switch {
	case err != nil:
		return err
	case rep == nil:
		fmt.Println("nothing")
	default:
		fmt.Println("converted")
	}
	return nil
}

// childIsOld holds the old version's locks until it is asked to end. With patience it only
// asks for them that long, as a daemon that is started meanwhile does.
func childIsOld(root string, patience time.Duration) error {
	for _, path := range (Options{Root: root}).oldLocks() {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		for end := time.Now().Add(patience); ; time.Sleep(5 * time.Millisecond) {
			got, err := flock.Try(f)
			if err != nil {
				return err
			}
			if got {
				break
			}
			if patience == 0 || time.Now().After(end) {
				fmt.Println("kept out")
				return nil
			}
		}
	}
	return untilAsked()
}

// childStartsAnother starts the old version as a harness does, which never asks how it
// ended, and prints its number.
func childStartsAnother() error {
	cmd := exec.Command(os.Args[0], "daemon")
	cmd.Env = append(os.Environ(), childEnv+"=old")
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil {
		return fmt.Errorf("it said %q: %w", line, err)
	}
	if err := os.WriteFile(filepath.Join(os.Getenv(childRoot), "..", "pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
		return err
	}
	return untilAsked()
}

// untilAsked says that the process is ready and waits for SIGTERM, or for the test to end.
func untilAsked() error {
	asked := make(chan os.Signal, 1)
	signal.Notify(asked, syscall.SIGTERM)
	over := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); close(over) }()
	fmt.Println("ready")
	if os.Getenv(childEnv) == "stubborn" {
		signal.Ignore(syscall.SIGTERM)
	}
	select {
	case <-asked:
		fmt.Println("asked")
	case <-over:
	}
	return nil
}

// child is a process of a test, which ends it.
type child struct {
	cmd *exec.Cmd
	// started is a time at which it certainly ran.
	started time.Time
	// in is its standard input: it also ends when that is closed, and was then not asked to.
	in   io.Closer
	done chan struct{}
	said string
}

// startChild starts this test binary as part, with args after its name, and waits until it
// is ready.
func startChild(t *testing.T, part, root string, args ...string) *child {
	t.Helper()
	c := &child{cmd: command(t, part, root, args...), done: make(chan struct{})}
	in, err := c.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewReader(out)
	first, err := lines.ReadString('\n')
	c.started, c.in = time.Now(), in
	go func() {
		defer close(c.done)
		rest, _ := io.ReadAll(lines)
		c.said = first + string(rest)
		_ = c.cmd.Wait()
	}()
	t.Cleanup(func() { _ = in.Close(); _ = c.cmd.Process.Kill(); <-c.done })
	if err != nil || first != "ready\n" && first != "kept out\n" {
		t.Fatalf("the child said %q, %v", first, err)
	}
	return c
}

// ended is what the child said, once it is gone.
func (c *child) ended(t *testing.T) string {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(time.Minute):
		t.Fatal("the child is still there")
	}
	return c.said
}

func (c *child) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

func command(t *testing.T, part, root string, args ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains([]string{"converter", "upgraded", "renewer", "user"}, part) {
		// A process of the older version runs another program than this one.
		older := filepath.Join(t.TempDir(), "relevo")
		copyFile(t, exe, older)
		if err := os.Chmod(older, 0o700); err != nil {
			t.Fatal(err)
		}
		exe = older
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), childEnv+"="+part, childRoot+"="+root, "XDG_STATE_HOME="+filepath.Dir(root))
	return cmd
}
