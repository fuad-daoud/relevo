package store

import (
	"errors"
	"strings"
	"testing"
)

func TestHandedOverErrorDropsTerminalControlsFromPeerText(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"handover", "takeover", ""} {
		err := &HandedOverError{
			Name: "bind\x1b[2Jing", To: "id\a", Label: "box\u009b31m-b", Kind: kind,
		}
		msg := err.Error()
		for _, bad := range []string{"\x1b", "\a", "\u009b"} {
			if strings.Contains(msg, bad) {
				t.Errorf("%s: error carries %q: %q", kind, bad, msg)
			}
		}
	}
}

// TestHandedOverErrorSaysWhereTheBindingIs pins the three sentences. Each names
// only what this machine can still do: nothing here takes a binding back.
func TestHandedOverErrorSaysWhereTheBindingIs(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		err  HandedOverError
		want string
	}{
		{HandedOverError{Name: "hw", To: "id-zen", Label: "zen", Kind: "handover"},
			`binding "hw" is handed over to zen; relevo unbind hw takes it off this machine's list`},
		{HandedOverError{Name: "hw", To: "id-zen", Label: "zen", Kind: "takeover"},
			`binding "hw" was taken over by zen; relevo unbind hw takes it off this machine's list`},
		{HandedOverError{Name: "hw", To: "id-zen"},
			`binding "hw" belongs to id-zen, and this machine keeps its history: use another name here`},
	} {
		if got := c.err.Error(); got != c.want {
			t.Errorf("Error() = %q, want %q", got, c.want)
		}
	}
}

func TestLeftRecordOfAnUnknownRecordIsNotFound(t *testing.T) {
	t.Parallel()

	// The first store has no database file, the second one has an empty one.
	empty := New(t.TempDir())
	opened := New(t.TempDir())
	if _, err := opened.DB(); err != nil {
		t.Fatalf("DB: %v", err)
	}
	for name, s := range map[string]*Store{"no database": empty, "no such record": opened} {
		t.Cleanup(func() { _ = s.Close() })
		if _, err := s.LeftRecord("missing"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: LeftRecord = %v, want not found", name, err)
		}
	}
}
