package config

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestUnknownSectionWritesNothing pins that a name outside the registry is
// refused by every entry point that takes a document, and that the refusal
// leaves the stored sections exactly as they were.
func TestUnknownSectionWritesNothing(t *testing.T) {
	t.Parallel()

	s := openStore(t)
	if _, err := s.Put(Candidates, []byte(placementCandidates)); err != nil {
		t.Fatalf("Put(candidates): %v", err)
	}
	before, err := s.Current()
	if err != nil {
		t.Fatalf("Current: %v", err)
	}

	if _, err := s.Put(Section("synk"), []byte(`{}`)); err == nil {
		t.Error("Put(synk) = nil, want a refusal")
	} else if !strings.Contains(err.Error(), "unknown config section") {
		t.Errorf("Put(synk) error = %v, want it to name the unknown section", err)
	}

	doc := map[Section]json.RawMessage{Section("synk"): json.RawMessage(`{}`)}
	if _, err := s.PutDoc(doc); err == nil {
		t.Error("PutDoc with an unknown section = nil, want a refusal")
	}

	after, err := s.Current()
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("stored sections = %v, want the %d before the refusal", after, len(before))
	}
	if _, ok := after[Section("synk")]; ok {
		t.Error("the refused section was stored")
	}
}
