//go:build !windows

package main

import (
	"errors"
	"io"
	"os"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// TestTheOldDaemonsSocketIsClosed passes one on the way v0.27.3 does when it becomes this
// version.
func TestTheOldDaemonsSocketIsClosed(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	fd, err := syscall.Dup(int(w.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv(oldListenerEnv, strconv.Itoa(fd))
	_, _ = oldRoot(t)
	if _, _, err := captureOutput(t, func() error { return run([]string{"daemon"}) }); err == nil {
		t.Fatal("a daemon ran on old data")
	}
	if err := r.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("it is still open: %v", err)
	}
	if _, set := os.LookupEnv(oldListenerEnv); set {
		t.Error("what it starts would close a file of its own")
	}
}
