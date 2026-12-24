package main

import (
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/proc"
	"github.com/fuad-daoud/relevo/internal/store"
)

// TestNewRuntimeAlwaysWiresTheTransport pins that a runtime built with no
// servers still carries a transport: the catch-up path needs one the moment a
// server is added while the daemon runs, and an empty servers section still
// means no remote client.
func TestNewRuntimeAlwaysWiresTheTransport(t *testing.T) {
	rt, err := newRuntime()
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}
	if rt.Transport == nil {
		t.Error("Transport = nil, want a transport regardless of the servers section")
	}
	if rt.Remote != nil {
		t.Error("Remote != nil, want no client with no servers configured")
	}
}

// TestNewRuntimeGivesBuildersTheStateTmpDir pins that the daemon's process
// runner names the state root's own temp dir, so a round's temporary files land
// there instead of the system temp the daemon inherited.
func TestNewRuntimeGivesBuildersTheStateTmpDir(t *testing.T) {
	rt, err := newRuntime()
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}
	r, ok := rt.Runner.(*proc.Runner)
	if !ok {
		t.Fatalf("Runner = %T, want *proc.Runner", rt.Runner)
	}
	if !strings.HasSuffix(r.TmpDir, "/tmp") || strings.Count(r.TmpDir, "/") < 2 {
		t.Errorf("Runner.TmpDir = %q, want the state root's own tmp directory", r.TmpDir)
	}
}

// TestNewRuntimeSetsTmpRoot pins that the daemon's runtime names a tmp root
// for its rounds' and checks' per-process entries. The wiring is pure
// construction: no process is spawned to check it.
func TestNewRuntimeSetsTmpRoot(t *testing.T) {
	rt, err := newRuntime()
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}
	if rt.TmpRoot == "" {
		t.Error(`TmpRoot = "", want the state root's own tmp directory`)
	}
}

// TestNewRuntimeSettlesWhatADeadRelevoStarted pins that every command looks for a start
// nobody finished, before it reads a binding. The start here is from another boot, so
// no process is looked for.
func TestNewRuntimeSettlesWhatADeadRelevoStarted(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	rt, err := newRuntime()
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}
	b := store.Binding{Name: "webshop", CWD: t.TempDir(), Round: 1, State: store.StateActive}
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		_, err := tx.RunnerStarting(store.RunnerStart{Part: store.PartRound, Token: "t", Site: "another-boot pid:[1] 0", Binding: &b})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	open := func() int {
		d, err := rt.Store.DB()
		if err != nil {
			t.Fatal(err)
		}
		rows, err := d.RunnersOpen("")
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	if n := open(); n != 1 {
		t.Fatalf("%d open starts, want the one just made", n)
	}
	if err := rt.Store.WithLock(func(*store.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if n := open(); n != 0 {
		t.Errorf("%d open starts after a lock, want none", n)
	}
}
