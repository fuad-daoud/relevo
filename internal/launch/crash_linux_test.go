package launch_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/launch"
	"github.com/fuad-daoud/relevo/internal/proc"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// The environment that turns TestSaverProcess into a relevo that is killed while it
// starts a round.
const (
	saverRoot = "RELEVO_TEST_SAVER_ROOT"
	saverStop = "RELEVO_TEST_SAVER_STOP"
	saverRuns = "RELEVO_TEST_SAVER_RUNS"
)

// stoppingRunner holds the start still, before or after its process is there, until its
// relevo is killed.
type stoppingRunner struct {
	*proc.Runner
	stop string
}

func (r stoppingRunner) Start(ctx context.Context, spec spawn.ProcSpec) (spawn.ProcHandle, error) {
	if r.stop == "before" {
		fmt.Println("stopped 0")
		select {}
	}
	h, err := r.Runner.Start(ctx, spec)
	fmt.Println("stopped", h.PID, err)
	select {}
}

// TestSaverProcess is the relevo that dies. It is no test unless the others start it.
func TestSaverProcess(t *testing.T) {
	root := os.Getenv(saverRoot)
	if root == "" {
		t.Skip("run by the tests of this file")
	}
	st := store.New(root)
	err := st.WithLock(func(tx *store.Tx) error {
		_, err := startRound2(tx, st, stoppingRunner{proc.New(), os.Getenv(saverStop)}, os.Getenv(saverRuns))
		return err
	})
	t.Fatalf("the start came back: %v", err)
}

// startRound2 starts round 2 of the binding with a shell script for its runner.
func startRound2(tx *store.Tx, st *store.Store, runner spawn.Runner, script string) (store.Binding, error) {
	b, err := tx.Load(name)
	if err != nil {
		return b, err
	}
	b.Round = 2
	b.Builder = store.Endpoint{Mode: store.ModeHeadless, LogPath: st.StreamPath(name, 2)}
	h, err := launch.Starter{Runner: runner, Now: time.Now, Tx: tx}.Start(context.Background(), spawn.ProcSpec{
		Dir: st.Root(), Argv: []string{"/bin/sh", "-c", script},
		LogPath: st.StreamPath(name, 2), StreamPath: st.StreamPath(name, 2),
	}, launch.Intent{Part: store.PartRound, Binding: b})
	b.Builder.PID, b.Builder.StartedAt = h.PID, h.StartedAt.Unix()
	return b, err
}

func seeded(t *testing.T) *store.Store {
	t.Helper()
	st := storetest.New(t)
	if err := st.Save(store.Binding{Name: name, CWD: t.TempDir(), State: store.StateActive, Round: 1}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(st.StreamPath(name, 2)), 0o755); err != nil {
		t.Fatal(err)
	}
	return st
}

// killSaver runs a relevo that stops while it starts round 2, kills it there, and
// returns the pid of the process it had started, 0 for none.
func killSaver(t *testing.T, st *store.Store, stop, script string) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSaverProcess$", "-test.v")
	cmd.Env = append(os.Environ(), saverRoot+"="+st.Root(), saverStop+"="+stop, saverRuns+"="+script)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var seen strings.Builder
	pid := -1
	lines := bufio.NewScanner(io.TeeReader(out, &seen))
	for pid < 0 && lines.Scan() {
		if rest, ok := strings.CutPrefix(lines.Text(), "stopped "); ok {
			pid, err = strconv.Atoi(strings.Fields(rest)[0])
		}
	}
	// This test's own child, by its handle.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if pid < 0 || err != nil {
		t.Fatalf("the saver did not get to its stop (%v):\n%s", err, seen.String())
	}
	if pid > 0 {
		t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) }) // a session of its own
	}
	return pid
}

func running(t *testing.T, pid int) bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	_, rest, _ := strings.Cut(string(raw), ") ")
	return !strings.HasPrefix(rest, "Z")
}

func TestCrashBetweenStartAndSaveFindsTheRunner(t *testing.T) {
	t.Parallel()
	st := seeded(t)
	pid := killSaver(t, st, "after", "sleep 300")

	b, err := st.Load(name)
	if err != nil || b.Round != 1 || b.Builder.PID != 0 {
		t.Fatalf("before: round %d, pid %d, %v; want the crash to have saved nothing", b.Round, b.Builder.PID, err)
	}
	runner := proc.New()
	launch.SettleWith(st, runner, nil)
	if err := st.SettleRunners(); err != nil {
		t.Fatal(err)
	}
	if b, err = st.Load(name); err != nil || b.Round != 2 || b.Builder.PID != pid {
		t.Fatalf("after: round %d, pid %d, %v; want round 2 with %d", b.Round, b.Builder.PID, err, pid)
	}
	h := spawn.ProcHandle{PID: b.Builder.PID, StartedAt: time.Unix(b.Builder.StartedAt, 0)}
	if alive, err := runner.Alive(t.Context(), h); err != nil || !alive {
		t.Fatalf("Alive = %t, %v: the saved start time is not the process's", alive, err)
	}
	if err := runner.Kill(t.Context(), h, b.Builder.LogPath); err != nil || running(t, pid) {
		t.Errorf("Kill = %v, running = %t: a stop has to reach a process that was found", err, running(t, pid))
	}
}

func TestStartingWithoutAProcessIsCleared(t *testing.T) {
	t.Parallel()
	st := seeded(t)
	killSaver(t, st, "before", "sleep 300")
	launch.SettleWith(st, proc.New(), nil)

	var started store.Binding
	if err := st.WithLock(func(tx *store.Tx) error {
		if r := tx.Unsettled(name); r != nil {
			t.Errorf("the start of round %d is not settled", r.Round)
		}
		b, err := tx.Load(name)
		if err != nil || b.Round != 1 || b.Builder.PID != 0 {
			t.Errorf("round %d, pid %d, %v; want the binding as it was", b.Round, b.Builder.PID, err)
		}
		// The way is free for the round to be started again.
		if started, err = startRound2(tx, st, proc.New(), "true"); err != nil {
			return err
		}
		return tx.Save(started)
	}); err != nil {
		t.Fatal(err)
	}
	if started.Builder.PID == 0 {
		t.Error("the round was not started again")
	}
}

// TestCrashAfterAShortRunnerKeepsWhatItLeft covers a process that is over before its
// relevo's death is noticed.
func TestCrashAfterAShortRunnerKeepsWhatItLeft(t *testing.T) {
	t.Parallel()
	st := seeded(t)
	pid := killSaver(t, st, "after", "echo worked; exit 7")
	for range 500 {
		if !running(t, pid) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	runner := proc.New()
	launch.SettleWith(st, runner, nil)
	if err := st.SettleRunners(); err != nil {
		t.Fatal(err)
	}
	b, err := st.Load(name)
	if err != nil || b.Round != 2 || b.Builder.PID != spawn.EndedPID {
		t.Fatalf("round %d, pid %d, %v; want round 2 with a process that ended", b.Round, b.Builder.PID, err)
	}
	h := spawn.ProcHandle{PID: b.Builder.PID, StartedAt: time.Unix(b.Builder.StartedAt, 0)}
	if alive, err := runner.Alive(t.Context(), h); err != nil || alive {
		t.Errorf("Alive = %t, %v, want ended", alive, err)
	}
	if code, ok := runner.ExitCode(t.Context(), h, b.Builder.LogPath); !ok || code != 7 {
		t.Errorf("ExitCode = %d, %t, want the 7 it left", code, ok)
	}
}

// crashingRunner dies at the point a relevo would, by a panic that unwinds the lock.
type crashingRunner struct {
	*proc.Runner
	before func()
	after  func(pid int)
}

func (r crashingRunner) Start(ctx context.Context, spec spawn.ProcSpec) (spawn.ProcHandle, error) {
	r.before()
	h, err := r.Runner.Start(ctx, spec)
	if err == nil {
		r.after(h.PID)
	}
	return h, err
}

// TestRestartNeverMakesTwoRunners has a daemon, the daemon that replaces it and a
// command work on one binding. Each starts the round when nothing runs, and dies at one
// point after the other.
func TestRestartNeverMakesTwoRunners(t *testing.T) {
	t.Parallel()
	st := seeded(t)
	errCrash := errors.New("crash")

	// Every step is under the store's lock, a file the race detector does not know.
	var mu sync.Mutex
	var pids []int
	step := 0
	alive := func() (n int) {
		for _, pid := range pids {
			if running(t, pid) {
				n++
			}
		}
		return n
	}
	t.Cleanup(func() {
		for _, pid := range pids {
			_ = syscall.Kill(-pid, syscall.SIGKILL) // sessions this test started
		}
	})

	relevo := func(root string, runner *proc.Runner) (err error) {
		own := store.New(root)
		defer func() { _ = own.Close() }()
		launch.SettleWith(own, runner, nil)
		defer func() {
			if r := recover(); r != nil {
				if r != any(errCrash) {
					panic(r)
				}
				err = errCrash
			}
		}()
		return own.WithLock(func(tx *store.Tx) error {
			mu.Lock()
			defer mu.Unlock()
			b, err := tx.Load(name)
			if err != nil {
				return err
			}
			h := spawn.ProcHandle{PID: b.Builder.PID, StartedAt: time.Unix(b.Builder.StartedAt, 0)}
			if b.Builder.PID != 0 {
				if up, err := runner.Alive(context.Background(), h); err != nil || up {
					if up && step%2 == 1 {
						// The round ends, so that there is a next start.
						step++
						return runner.Kill(context.Background(), h, b.Builder.LogPath)
					}
					step++
					return err
				}
			}
			if n := alive(); n != 0 {
				t.Errorf("a start beside %d processes that run", n)
			}
			step++
			at := step % 4
			crash := func(when int) {
				if at == when {
					panic(errCrash)
				}
			}
			started, err := startRound2(tx, own, crashingRunner{runner, func() { crash(0) }, func(pid int) {
				pids = append(pids, pid)
				crash(1)
			}}, "sleep 300")
			if err != nil {
				return err
			}
			crash(2)
			return tx.Save(started)
		})
	}

	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runner := proc.New()
			for range 12 {
				if err := relevo(st.Root(), runner); err != nil && !errors.Is(err, errCrash) {
					t.Errorf("relevo: %v", err)
				}
			}
		}()
	}
	wg.Wait()

	if n := alive(); n > 1 {
		t.Errorf("%d processes run for one round", n)
	}
	if len(pids) < 3 {
		t.Errorf("%d starts, want enough of them to prove something", len(pids))
	}
}
