package store

import (
	"strings"
	"testing"
)

// TestListMergesBatchedOverlaysByRecordID pins what one batched listing
// preserves: live documents land on the bindings whose ids they carry, bindings
// without one read as zeros, and a malformed one ruins only its own binding.
func TestListMergesBatchedOverlaysByRecordID(t *testing.T) {
	s := newStore(t)
	save := func(b Binding) {
		t.Helper()
		if err := s.Save(b); err != nil {
			t.Fatalf("Save %s: %v", b.Name, err)
		}
	}

	save(newBinding("plain", "/repo/plain"))

	first := newBinding("first", "/repo/first")
	first.Builder.StreamOffset = 111
	first.Builder.RemoteLive = &LiveFacts{PID: 4711}
	save(first)

	second := newBinding("second", "/repo/second")
	second.Builder.StreamOffset = 333
	save(second)

	save(newBinding("broken", "/repo/broken"))
	// Valid JSON of another shape, so the read warns and takes the binding without its
	// live fields, and the others are whole.
	if err := testDB(t, s).LiveUpdate(bindingRow(t, s, "broken").ID, func(string) (string, error) { return `[1,2]`, nil }); err != nil {
		t.Fatalf("seed malformed document: %v", err)
	}

	listed, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listed) != 4 {
		t.Fatalf("List returned %d bindings, want 4", len(listed))
	}
	byName := make(map[string]Binding, len(listed))
	for _, b := range listed {
		byName[b.Name] = b
	}

	if got := byName["plain"]; got.Builder.StreamOffset != 0 || got.Builder.RemoteLive != nil {
		t.Errorf("plain reads %+v, want zeros", got.Builder)
	}
	if got := byName["first"]; got.Builder.StreamOffset != 111 ||
		got.Builder.RemoteLive == nil || got.Builder.RemoteLive.PID != 4711 {
		t.Errorf("first reads offset %d live %+v, want 111 and PID 4711", got.Builder.StreamOffset, got.Builder.RemoteLive)
	}
	if got := byName["second"]; got.Builder.StreamOffset != 333 || got.Builder.RemoteLive != nil {
		t.Errorf("second reads offset %d live %+v, want 333 and no live view", got.Builder.StreamOffset, got.Builder.RemoteLive)
	}
	if got := byName["broken"]; got.Builder.StreamOffset != 0 || got.Builder.RemoteLive != nil {
		t.Errorf("malformed row reads offset %d live %+v, want zeros", got.Builder.StreamOffset, got.Builder.RemoteLive)
	}
}

// TestListFailsWhenTheOverlayScanFails pins that a dead overlay file fails the
// whole listing rather than returning half-merged rows.
func TestListFailsWhenTheOverlayScanFails(t *testing.T) {
	s := newStore(t)
	if err := s.Save(newBinding("api", "/repo/a")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	d, err := s.DB()
	if err != nil {
		t.Fatalf("DB: %v", err)
	}
	// Closing only the private database leaves the shared rows readable but
	// the overlay scan dead, which is exactly the fault the batch read must
	// report instead of hiding.
	if err := d.Private().Close(); err != nil {
		t.Fatalf("close the private database: %v", err)
	}
	_, err = s.List()
	if err == nil || !strings.Contains(err.Error(), "live documents") {
		t.Errorf("List over a dead overlay file = %v, want an error naming the live read", err)
	}
}
