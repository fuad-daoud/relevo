package db

import (
	"path/filepath"
	"testing"
)

// TestReadOnlyOpenIsScopedByMachine pins that a read-only handle carries its
// machine too: rows are scoped to the one that wrote them, so a handle opened
// with the writer's id sees the row and one opened with any other sees nothing.
func TestReadOnlyOpenIsScopedByMachine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stores")
	const machine = "01AAAAAAAAAAAAAAAAAAAAAAAA"

	w, err := Open(path, Options{Machine: machine})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	saveBinding(t, w, newTestBinding("api", repoSeenAt))
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	own, err := Open(path, Options{ReadOnly: true, Machine: machine})
	if err != nil {
		t.Fatalf("Open own machine: %v", err)
	}
	t.Cleanup(func() { _ = own.Close() })
	if _, ok, err := own.LiveBinding("", "api"); err != nil || !ok {
		t.Errorf("own-machine LiveBinding = (_, %v, %v), want the saved row", ok, err)
	}

	other, err := Open(path, Options{ReadOnly: true, Machine: "01BBBBBBBBBBBBBBBBBBBBBBBB"})
	if err != nil {
		t.Fatalf("Open other machine: %v", err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if _, ok, err := other.LiveBinding("", "api"); err != nil || ok {
		t.Errorf("other-machine LiveBinding = (_, %v, %v), want no row", ok, err)
	}
	if list, err := other.LiveBindings(""); err != nil {
		t.Fatalf("other-machine LiveBindings: %v", err)
	} else if len(list) != 0 {
		t.Errorf("other-machine LiveBindings = %+v, want no rows", list)
	}
}
