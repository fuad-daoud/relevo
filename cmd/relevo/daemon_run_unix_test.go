//go:build unix

package main

import (
	"context"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/store"
)

// runTestDaemon runs the whole daemon in this process over the state root of the
// environment, sampled for idleness every few milliseconds.
func runTestDaemon(t *testing.T, autoExitAfter time.Duration) <-chan error {
	t.Helper()
	poll := idlePoll
	idlePoll = 5 * time.Millisecond
	t.Cleanup(func() { idlePoll = poll })
	done := make(chan error, 1)
	go func() { done <- runDaemon(20*time.Millisecond, "", autoExitAfter) }()
	return done
}

// waitDaemonRecord waits until the daemon of root has written its record, which
// it does once it is up.
func waitDaemonRecord(t *testing.T, root string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if info, ok, err := readDaemonRecord(root); err == nil && ok && info.PID == os.Getpid() {
			return
		}
	}
	t.Fatal("the daemon never recorded itself")
}

// TestAnIdleDaemonLeavesNothingHeld runs a started daemon to its idle end: it
// removes its record, frees its lock, and with nothing left to do starts no
// other.
func TestAnIdleDaemonLeavesNothingHeld(t *testing.T) {
	starts := countStarts(t)
	root := verbHome(t)
	select {
	case err := <-runTestDaemon(t, time.Millisecond):
		if err != nil {
			t.Fatalf("runDaemon: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("an idle daemon stayed")
	}
	if running, err := store.New(root).DaemonRunning(); err != nil || running {
		t.Errorf("DaemonRunning after the exit = %v, %v, want false", running, err)
	}
	if _, ok, err := readDaemonRecord(root); err != nil || ok {
		t.Errorf("the record after the exit = %v, %v, want none", ok, err)
	}
	if got := starts(); len(got) != 0 {
		t.Errorf("an idle daemon started %v", got)
	}
}

// onMessage calls do when msg is logged, on the logging goroutine and before the
// log call returns.
type onMessage struct {
	slog.Handler
	msg string
	do  func()
}

func (h onMessage) Enabled(context.Context, slog.Level) bool { return true }

func (h onMessage) Handle(_ context.Context, r slog.Record) error {
	if r.Message == h.msg {
		h.do()
	}
	return nil
}

// TestAnIdleDaemonHandsOverLateWork runs a daemon to its idle end and stores work
// in the gap that matters: the daemon has decided to leave and still holds its
// lock, so the verb that stored it saw a daemon and started none.
func TestAnIdleDaemonHandsOverLateWork(t *testing.T) {
	starts := countStarts(t)
	root := verbHome(t)
	st := store.New(root)
	t.Cleanup(func() { _ = st.Close() })
	var stored atomic.Bool
	// SetDefault also sends the log package's output to the handler.
	logger, out, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(onMessage{Handler: slog.DiscardHandler, msg: daemonIdleMessage, do: func() {
		if running, err := store.New(root).DaemonRunning(); err != nil || !running {
			t.Errorf("DaemonRunning while the daemon leaves = %v, %v, want true", running, err)
		}
		storeOwedReport(t, st, root)
		stored.Store(true)
	}}))
	t.Cleanup(func() {
		slog.SetDefault(logger)
		log.SetOutput(out)
		log.SetFlags(flags)
	})

	select {
	case err := <-runTestDaemon(t, time.Millisecond):
		if err != nil {
			t.Fatalf("runDaemon: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("an idle daemon stayed")
	}
	if !stored.Load() {
		t.Fatal("the daemon left without saying it is idle")
	}
	if got := starts(); len(got) != 1 || got[0] != root {
		t.Errorf("starts = %v, want one for %s", got, root)
	}
}

// storeOwedReport leaves a report its MasterMind has not taken: work for a daemon
// that starts no process.
func storeOwedReport(t *testing.T, st *store.Store, root string) {
	t.Helper()
	if err := st.Save(store.Binding{Name: "b", CWD: root, Round: 1, State: store.StateActive}); err != nil {
		t.Errorf("Save: %v", err)
	}
	if err := st.AppendLog("b", store.LogEntry{
		TS: time.Now(), Round: 1, Direction: store.DirToMasterMind, Kind: store.KindReport,
	}); err != nil {
		t.Errorf("AppendLog: %v", err)
	}
}

// TestAStoppedDaemonStartsNoOther pins that a person's stop is the end of it,
// even with work left: only a daemon that left by itself looks for a successor.
func TestAStoppedDaemonStartsNoOther(t *testing.T) {
	// The test process takes the signal itself, whenever the daemon listens.
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, syscall.SIGTERM)
	t.Cleanup(func() { signal.Stop(caught) })

	starts := countStarts(t)
	root := verbHome(t)
	st := store.New(root)
	t.Cleanup(func() { _ = st.Close() })
	storeOwedReport(t, st, root)

	done := runTestDaemon(t, time.Hour)
	waitDaemonRecord(t, root)
	for {
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatalf("signal: %v", err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("runDaemon: %v", err)
			}
			if a := daemonActivityNow(root, nil, st); !a.busy() {
				t.Fatalf("activity = %+v, want work left behind", a)
			}
			if got := starts(); len(got) != 0 {
				t.Errorf("a stopped daemon started %v", got)
			}
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}
