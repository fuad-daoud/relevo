package db

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/flock"
)

// shortWait is the limit a test gives a write that must not get its turn.
const shortWait = 50 * time.Millisecond

// holdTurn takes path's write turn the way another process would.
func holdTurn(t *testing.T, path string) (release func()) {
	t.Helper()
	release, err := flock.Acquire(context.Background(), writeLockPath(path), time.Second)
	if err != nil {
		t.Fatalf("hold the write turn: %v", err)
	}
	t.Cleanup(release)
	return release
}

// requireTurnFree fails when path's write turn is still held.
func requireTurnFree(t *testing.T, path string) {
	t.Helper()
	release, err := flock.Acquire(context.Background(), writeLockPath(path), time.Second)
	if err != nil {
		t.Fatalf("the write turn is still held: %v", err)
	}
	release()
}

func TestTxWaitsForItsTurnThenIsBusy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	d := directOpen(t, path, Options{BeginRetry: shortWait})
	release := holdTurn(t, path)

	ran := false
	err := d.Tx(func(*Tx) error { ran = true; return nil })
	if !errors.Is(err, ErrBusy) || !errors.Is(err, flock.ErrTimeout) {
		t.Errorf("Tx while another writer has the turn = %v, want ErrBusy from the queue", err)
	}
	if ran {
		t.Error("fn ran without a turn to write")
	}

	release()
	if err := d.KVPut("k", []byte(`1`)); err != nil {
		t.Errorf("write after the turn came free: %v", err)
	}
}

// TestTxGivesItsTurnBack covers every way out of a transaction: one that kept
// the turn would stop every writer on the machine.
func TestTxGivesItsTurnBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	d := directOpen(t, path, Options{BeginRetry: time.Second})
	errWork := errors.New("the work failed")
	cases := []struct {
		name string
		run  func()
	}{
		{"commit", func() { _ = d.Tx(func(*Tx) error { return nil }) }},
		{"rollback", func() { _ = d.Tx(func(*Tx) error { return errWork }) }},
		{"a begin that never succeeds", func() {
			setBeginHook(t, busyInsideATransaction)
			_ = d.Tx(func(*Tx) error { return nil })
			setBeginHook(t, nil)
		}},
		{"a panic", func() {
			defer func() { _ = recover() }()
			_ = d.Tx(func(tx *Tx) error {
				if err := tx.KVPut("panicked", []byte(`1`)); err != nil {
					t.Errorf("KVPut: %v", err)
				}
				panic("the callback broke")
			})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.run()
			requireTurnFree(t, path)
			requirePooledConnBegins(t, d)
		})
	}
	if _, ok, err := d.KVGet("panicked"); err != nil || ok {
		t.Errorf("KVGet of the panicked write = %v, %v, want absent", ok, err)
	}
}

// TestOpenQueuesBeforeItWrites pins the two writes an open makes: the switch of
// an empty file to WAL, and the migrations. A current file needs neither, so it
// opens while another process writes.
func TestOpenQueuesBeforeItWrites(t *testing.T) {
	current := filepath.Join(t.TempDir(), "current.db")
	if err := directOpen(t, current, Options{}).Close(); err != nil {
		t.Fatalf("close the current file: %v", err)
	}
	empty := filepath.Join(t.TempDir(), "empty.db")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatalf("create the empty file: %v", err)
	}
	old := filepath.Join(t.TempDir(), "old.db")
	raw, err := OpenRaw(old)
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at TEXT)`); err != nil {
		t.Fatalf("create schema_version: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close the old file: %v", err)
	}

	for path, queues := range map[string]bool{current: false, empty: true, old: true} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			release := holdTurn(t, path)
			d, err := OpenWith(path, Options{BeginRetry: shortWait})
			if err == nil {
				_ = d.Close()
			}
			if queues != errors.Is(err, ErrBusy) || (!queues && err != nil) {
				t.Errorf("open while another process writes = %v, want busy %v", err, queues)
			}
			if fi, err := os.Stat(empty); path == empty && (err != nil || fi.Size() != 0) {
				t.Errorf("the empty file was written to out of turn: %v, %v", fi, err)
			}
			release()
			d = directOpen(t, path, Options{BeginRetry: time.Second})
			if have, know := d.SchemaVersions(); have != know {
				t.Errorf("schema after the turn came free = %d, want %d", have, know)
			}
		})
	}
}

func TestTwoSpellingsOfOneFileShareAQueue(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "relevo.db")
	d := directOpen(t, path, Options{BeginRetry: shortWait})
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	holdTurn(t, filepath.Join(link, "relevo.db"))
	if err := d.KVPut("k", []byte(`1`)); !errors.Is(err, ErrBusy) {
		t.Errorf("write while the other spelling has the turn = %v, want ErrBusy", err)
	}
}

// TestReadOnlyOpenLeavesNoLockFile pins that a reader neither needs a directory
// it can write nor waits for a writer.
func TestReadOnlyOpenLeavesNoLockFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	if err := directOpen(t, path, Options{}).Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := os.Remove(writeLockPath(path)); err != nil {
		t.Fatalf("remove the lock file: %v", err)
	}
	d, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if _, err := os.Stat(writeLockPath(path)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a read-only open left a lock file: %v", err)
	}
}

// TestOpenWhereNothingCanBeWritten covers a harness's sandbox: the files are
// there and readable, and the directory takes no writes.
func TestOpenWhereNothingCanBeWritten(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes past file permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "relevo.db")
	if err := directOpen(t, path, Options{}).Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := os.Remove(writeLockPath(path)); err != nil {
		t.Fatalf("remove the lock file: %v", err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	// SQLite cannot read a write-ahead-logged file without its shared memory
	// file, and cannot make one here.
	ro, err := OpenReadOnly(path)
	if err == nil {
		_ = ro.Close()
	}
	if !errors.Is(err, ErrNotWritable) {
		t.Errorf("read-only open in a directory that takes no writes = %v, want ErrNotWritable", err)
	}

	for _, name := range []string{"relevo.db", "absent.db"} {
		d, err := OpenWith(filepath.Join(dir, name), Options{})
		if err == nil {
			_ = d.Close()
		}
		if !errors.Is(err, ErrNotWritable) || !errors.Is(err, ErrOpen) {
			t.Errorf("open %s in a directory that takes no writes = %v, want ErrNotWritable", name, err)
		}
	}
}

// codedError is an error carrying a SQLite result code, as the driver's do.
type codedError int

func (e codedError) Error() string { return fmt.Sprintf("sqlite result %d", int(e)) }
func (e codedError) Code() int     { return int(e) }

func TestARefusedWriteIsNotWritable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nothing", nil, false},
		{"a read-only database", codedError(8), true},
		{"a directory that takes no new file", codedError(1544), true},
		{"a file that was moved away", codedError(1032), false},
		{"a full disk", codedError(13), false},
		{"a read-only file system", &os.PathError{Op: "open", Path: "x", Err: syscall.EROFS}, true},
		{"no permission", &os.PathError{Op: "open", Path: "x", Err: syscall.EACCES}, true},
		{"a missing file", &os.PathError{Op: "open", Path: "x", Err: syscall.ENOENT}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mapBusy(tc.err)
			if errors.Is(got, ErrNotWritable) != tc.want {
				t.Errorf("mapBusy(%v) = %v, want ErrNotWritable %v", tc.err, got, tc.want)
			}
			if tc.err != nil && !errors.Is(got, tc.err) {
				t.Errorf("mapBusy(%v) = %v, which lost the cause", tc.err, got)
			}
		})
	}
}

// TestWritingAReadOnlyHandleIsNotWritable drives the engine's own refusal.
func TestWritingAReadOnlyHandleIsNotWritable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	if err := directOpen(t, path, Options{}).Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	d, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.KVPut("k", []byte(`1`)); !errors.Is(err, ErrNotWritable) {
		t.Errorf("write through a read-only handle = %v, want ErrNotWritable", err)
	}
}

// TestHoldWritesWaitsForTheOpenTransaction pins what a daemon relies on before
// it replaces itself: the transaction that is open commits, no new one starts in
// either file, and release lets them go on.
func TestHoldWritesWaitsForTheOpenTransaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	d, err := OpenSplit(path, Options{BeginRetry: shortWait})
	if err != nil {
		t.Fatalf("OpenSplit: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	inside, finish := make(chan struct{}), make(chan struct{})
	committed := make(chan error, 1)
	go func() {
		committed <- d.Tx(func(tx *Tx) error {
			close(inside)
			<-finish
			return tx.KVPut("open", []byte(`1`))
		})
	}()
	<-inside
	if _, err := d.HoldWrites(50 * time.Millisecond); !errors.Is(err, ErrBusy) {
		t.Fatalf("HoldWrites beside an open transaction = %v, want ErrBusy at its limit", err)
	}
	time.AfterFunc(50*time.Millisecond, func() { close(finish) })
	release, err := d.HoldWrites(30 * time.Second)
	if err != nil {
		t.Fatalf("HoldWrites: %v", err)
	}
	if err := <-committed; err != nil {
		t.Errorf("the transaction HoldWrites waited for: %v", err)
	}
	for _, h := range []*DB{d, d.Local()} {
		if err := h.KVPut("late", []byte(`1`)); !errors.Is(err, ErrBusy) {
			t.Errorf("write to %s while writes are held = %v, want ErrBusy", h.Path(), err)
		}
	}
	release()
	for _, h := range []*DB{d, d.Local()} {
		if err := h.KVPut("late", []byte(`1`)); err != nil {
			t.Errorf("write to %s after release: %v", h.Path(), err)
		}
	}
}

// TestHoldWritesLetsGoOfBothWhenOneIsBusy pins that a hold that fails leaves
// nothing held.
func TestHoldWritesLetsGoOfBothWhenOneIsBusy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	d, err := OpenSplit(path, Options{})
	if err != nil {
		t.Fatalf("OpenSplit: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	holdTurn(t, SplitPath(path))
	if _, err := d.HoldWrites(50 * time.Millisecond); !errors.Is(err, ErrBusy) {
		t.Fatalf("HoldWrites beside a writer of the local file = %v, want ErrBusy", err)
	}
	requireTurnFree(t, path)
}
