package store

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// TestWrittenElsewhereErrorNamesTheMachine pins the sentence: it names the machine
// by its label when it has one, and by its id when it does not, and carries none of
// the control bytes a peer can put in either.
func TestWrittenElsewhereErrorNamesTheMachine(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		err  WrittenElsewhereError
		want string
	}{
		{WrittenElsewhereError{Name: "hw", Writer: "id-zen", Label: "zen"},
			`binding "hw" belongs to zen, and this machine keeps its history: use another name here`},
		{WrittenElsewhereError{Name: "hw", Writer: "id-zen"},
			`binding "hw" belongs to id-zen, and this machine keeps its history: use another name here`},
	} {
		if got := c.err.Error(); got != c.want {
			t.Errorf("Error() = %q, want %q", got, c.want)
		}
	}
	for _, label := range []string{"", "box\u009b31m-b"} {
		msg := (&WrittenElsewhereError{Name: "bind\x1b[2Jing", Writer: "id\a", Label: label}).Error()
		if strings.ContainsAny(msg, "\x1b\a\u009b") {
			t.Errorf("label %q: the error carries control bytes: %q", label, msg)
		}
	}
}

func TestAnUnknownForeignRecordIsNotFound(t *testing.T) {
	t.Parallel()

	// The first store has no database file, the second one has an empty one.
	empty := New(t.TempDir())
	opened := New(t.TempDir())
	if _, err := opened.DB(); err != nil {
		t.Fatalf("DB: %v", err)
	}
	for name, s := range map[string]*Store{"no database": empty, "no such record": opened} {
		t.Cleanup(func() { _ = s.Close() })
		if _, err := s.ForeignRecord("missing"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: ForeignRecord = %v, want not found", name, err)
		}
	}
}

// TestAFailedForeignReadIsNotAMissingBinding pins that load and a sealed round file
// report the read that failed: a chain ends on a member that answers not found, and a
// failed read says nothing about whether the member is there.
func TestAFailedForeignReadIsNotAMissingBinding(t *testing.T) {
	t.Parallel()

	s := New(t.TempDir())
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.DB(); err != nil {
		t.Fatalf("DB: %v", err)
	}
	path := s.ReportPath("webshop", 1)
	if _, err := s.Load("webshop"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Load before the failure = %v, want not found", err)
	}
	if _, _, _, found, err := s.sealedLookup(path); err != nil || found {
		t.Fatalf("sealedLookup before the failure = %v, %v, want not found", found, err)
	}

	// Of the reads of a record by name, only the foreign one asks who created it.
	raw, err := db.OpenRaw(db.SharedPath(s.StoresDir()))
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.Exec(`ALTER TABLE binding_record RENAME COLUMN origin TO origin_gone`); err != nil {
		t.Fatalf("break the foreign read: %v", err)
	}

	_, err = s.Load("webshop")
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrWrittenElsewhere) {
		t.Errorf("Load = %v, want the failed read", err)
	}
	if _, _, _, _, err := s.sealedLookup(path); err == nil || !strings.Contains(err.Error(), "foreign record") {
		t.Errorf("sealedLookup of %s = %v, want the failed read", filepath.Base(path), err)
	}
}
