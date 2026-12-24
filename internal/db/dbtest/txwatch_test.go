package dbtest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// TestACallOutInsideATransactionIsABreach pins what dbtest.Main acts on: a call
// in a write transaction of either database stays in the record and fails the
// binary, and one outside, or in a read, does not.
func TestACallOutInsideATransactionIsABreach(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	t.Cleanup(func() { outside.breaches = nil })

	TxLint()
	if _, _, err := d.KVGet("none"); err != nil {
		t.Fatalf("KVGet: %v", err)
	}
	if code := outside.check(); code != 0 {
		t.Errorf("a call outside a transaction: check = %d, want 0", code)
	}
	for name, file := range map[string]*db.DB{"shared": d, "private": d.Private()} {
		outside.breaches = nil
		if err := file.Tx(func(*db.Tx) error { TxLint(); return nil }); err != nil {
			t.Fatalf("Tx: %v", err)
		}
		if code := outside.check(); code != 1 {
			t.Errorf("a call inside a transaction of the %s database: check = %d, want 1", name, code)
		}
	}
}

type outsideFake struct{ last string }

func (f *outsideFake) Watched(context.Context, string) { TxLint(); f.last = "watched" }

func (f *outsideFake) Panics(m map[string]int) { TxLint(); m["x"]++ }

// TestRequireTxLintCallsEveryMethod pins that the check reaches each method of the
// interface, also one that cannot work on empty arguments, and leaves no breach.
func TestRequireTxLintCallsEveryMethod(t *testing.T) {
	f := &outsideFake{}
	RequireTxLint[interface {
		Watched(context.Context, string)
		Panics(map[string]int)
	}](t, f)
	if f.last != "watched" {
		t.Error("RequireTxLint did not call the method")
	}
	if code := outside.check(); code != 0 {
		t.Errorf("check after RequireTxLint = %d, want 0", code)
	}
}

const callsOutEnv = "RELEVO_DBTEST_CALLS_OUT"

// TestMainFailsABinaryThatCalledOut pins that Main acts on the record: the child's
// only test passes, so nothing but the lint can fail it.
func TestMainFailsABinaryThatCalledOut(t *testing.T) {
	if os.Getenv(callsOutEnv) != "" {
		d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = d.Close() }()
		if err := d.Tx(func(*db.Tx) error { TxLint(); return nil }); err != nil {
			t.Fatalf("Tx: %v", err)
		}
		return
	}
	child := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	child.Env = append(os.Environ(), callsOutEnv+"=1")
	out, err := child.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "PASS") || !strings.Contains(string(out), outside.what) {
		t.Errorf("a binary whose passing test called out in a transaction: %v, want a failure that names the call\n%s", err, out)
	}
}
