package dbtest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// txFrame is the function every write transaction runs its callback under.
const txFrame = "internal/db.(*DB).tx("

// txWatch records the stacks on which something happened inside a write
// transaction that must not happen there.
type txWatch struct {
	what string

	mu       sync.Mutex
	breaches []string
}

// note records the caller's stack when a write transaction is open on it.
func (w *txWatch) note() {
	stack := make([]byte, 64<<10)
	stack = stack[:runtime.Stack(stack, false)]
	if !strings.Contains(string(stack), txFrame) {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.breaches = append(w.breaches, string(stack))
}

// take runs fn and returns the breaches it caused, out of the record.
func (w *txWatch) take(fn func()) []string {
	w.mu.Lock()
	before := len(w.breaches)
	w.mu.Unlock()
	fn()
	w.mu.Lock()
	defer w.mu.Unlock()
	caught := append([]string(nil), w.breaches[before:]...)
	w.breaches = w.breaches[:before]
	return caught
}

// check returns the exit code of a binary whose tests left these breaches.
func (w *txWatch) check() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.breaches) == 0 {
		return 0
	}
	fmt.Fprintf(os.Stderr, "dbtest: %s (%d time(s)). One of them:\n%s\n", w.what, len(w.breaches), w.breaches[0])
	return 1
}

// outside records each time a test left the process while a write transaction was
// open. Every other writer on the machine waits for that transaction, so one that
// waits for git, for a process or for another machine stops them all, for as long
// as the slowest of these takes.
var outside = txWatch{what: "git, a process or another machine was called inside a write transaction; call it first"}

// TxLint is what stands for the outside in a test calls first: a fake of git, of
// the process runner or of a remote machine, and the observer of the real git.
// dbtest.Main fails a binary in which one was called with a write transaction open
// on the same goroutine.
func TxLint() { outside.note() }

// RequireTxLint fails the test for each method of I that fake answers without
// calling TxLint, so a method added to a fake cannot escape the lint. It calls them
// all with zero values, inside a write transaction. It must not run beside
// parallel tests.
func RequireTxLint[I any](t *testing.T, fake I) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	// An empty path is the working directory to whatever a method does with it.
	t.Chdir(t.TempDir())

	iface := reflect.TypeFor[I]()
	for i := range iface.NumMethod() {
		name := iface.Method(i).Name
		method := reflect.ValueOf(fake).MethodByName(name)
		caught := outside.take(func() {
			if err := d.Tx(func(*db.Tx) error { callWithZeroes(method); return nil }); err != nil {
				t.Fatalf("Tx: %v", err)
			}
		})
		if len(caught) == 0 {
			t.Errorf("%T.%s does not call TxLint", fake, name)
		}
	}
}

func callWithZeroes(method reflect.Value) {
	// The lint is asked first, so what a method makes of its empty arguments, a
	// panic included, says nothing about it.
	defer func() { _ = recover() }()
	var args []reflect.Value
	for i := range method.Type().NumIn() {
		in := method.Type().In(i)
		switch {
		case i == method.Type().NumIn()-1 && method.Type().IsVariadic():
		case in == reflect.TypeFor[context.Context]():
			args = append(args, reflect.ValueOf(context.Background()))
		default:
			args = append(args, reflect.Zero(in))
		}
	}
	method.Call(args)
}
