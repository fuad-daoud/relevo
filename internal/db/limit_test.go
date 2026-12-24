package db

import (
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/hlc"
)

func putLimit(t *testing.T, d *DB, l Limit) bool {
	t.Helper()
	l.UpdatedAt = consentNow()
	var kept bool
	if err := d.Tx(func(tx *Tx) error {
		var err error
		kept, err = tx.LimitPut(l)
		return err
	}); err != nil {
		t.Fatalf("LimitPut(%+v): %v", l, err)
	}
	return kept
}

// TestTheNewestLimitStays pins which of two writes of one subject is kept: the later
// stamp, and between two of one stamp the higher machine. A clear is a write like any
// other, so an older reading of the limit cannot undo it.
func TestTheNewestLimitStays(t *testing.T) {
	t.Parallel()
	held := Limit{Subject: "anthropic", Stamp: 100, Machine: "m5"} // cleared
	for _, tc := range []struct {
		name    string
		stamp   hlc.Stamp
		machine string
		kept    bool
	}{
		{"older", 99, "m9", false},
		{"the same write again", 100, "m5", false},
		{"of one stamp, a lower machine", 100, "m4", false},
		{"of one stamp, a higher machine", 100, "m6", true},
		{"newer", 101, "m1", true},
	} {
		d := openTestDB(t)
		if !putLimit(t, d, held) {
			t.Fatal("the first write was refused")
		}
		arriving := Limit{Subject: "anthropic", Value: json.RawMessage(`[1]`), Stamp: tc.stamp, Machine: tc.machine}
		if kept := putLimit(t, d, arriving); kept != tc.kept {
			t.Errorf("%s: kept = %v, want %v", tc.name, kept, tc.kept)
		}
		rows, err := d.Limits("")
		if err != nil || len(rows) != 1 {
			t.Fatalf("Limits = %+v, %v, want one row", rows, err)
		}
		if back := rows[0].Value != nil; back != tc.kept {
			t.Errorf("%s: the limit is back = %v, want %v", tc.name, back, tc.kept)
		}
		want := held
		if tc.kept {
			want = arriving
		}
		if rows[0].Stamp != want.Stamp || rows[0].Machine != want.Machine || !rows[0].UpdatedAt.Equal(consentNow()) {
			t.Errorf("%s: row = %+v, want the stamp and machine of %+v", tc.name, rows[0], want)
		}
	}
}

// TestLimitsAreReadByScopeAndEdit pins the order and the reach of a read: the rows of
// one scope, in the order they were edited, whatever their names.
func TestLimitsAreReadByScopeAndEdit(t *testing.T) {
	t.Parallel()
	d := openConsentDB(t, filepath.Join(t.TempDir(), "stores"), "here")
	for i, l := range []Limit{{Subject: "z"}, {Subject: "a"}, {Scope: ServeScope, Subject: "z"}} {
		l.Stamp = hlc.Stamp(i + 1)
		l.Value = json.RawMessage(`[]`)
		putLimit(t, d, l)
	}
	for scope, want := range map[string]string{"": "z a", ServeScope: "z"} {
		rows, err := d.Limits(scope)
		if err != nil {
			t.Fatalf("Limits(%q): %v", scope, err)
		}
		var subjects []string
		for _, r := range rows {
			subjects = append(subjects, r.Subject)
			if r.Scope != scope || r.Machine != "here" {
				t.Errorf("row = %+v, want one of scope %q made here", r, scope)
			}
		}
		if got := strings.Join(subjects, " "); got != want {
			t.Errorf("subjects of %q = %q, want %q", scope, got, want)
		}
	}
}

// TestALimitNeedsAStamp pins that a row without a place in the order of edits, or with
// one its column cannot hold, is refused.
func TestALimitNeedsAStamp(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	for _, stamp := range []hlc.Stamp{0, math.MaxInt64 + 1} {
		err := d.Tx(func(tx *Tx) error {
			_, err := tx.LimitPut(Limit{Subject: "anthropic", Stamp: stamp, UpdatedAt: time.Now()})
			return err
		})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("LimitPut with stamp %d = %v, want ErrInvalid", stamp, err)
		}
	}
}

// TestLocalLimitsStayPrivate pins that a limit of this machine alone reads back by
// scope, and that the shared database has none of it.
func TestLocalLimitsStayPrivate(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	if err := d.Private().Tx(func(tx *Tx) error {
		if v, err := tx.LocalLimitValue("", "claude/p/m"); err != nil || v != nil {
			t.Errorf("LocalLimitValue before a write = %s, %v, want none", v, err)
		}
		for _, v := range []string{`[1]`, `[2]`} {
			if err := tx.LocalLimitPut("", "claude/p/m", []byte(v)); err != nil {
				return err
			}
		}
		v, err := tx.LocalLimitValue("", "claude/p/m")
		if string(v) != `[2]` {
			t.Errorf("LocalLimitValue = %s, want the last write", v)
		}
		return err
	}); err != nil {
		t.Fatalf("Tx: %v", err)
	}
	if rows, err := d.LocalLimits(""); err != nil || len(rows) != 1 || rows[0].Subject != "claude/p/m" || string(rows[0].Value) != `[2]` {
		t.Errorf("LocalLimits = %+v, %v, want the one row", rows, err)
	}
	if rows, err := d.LocalLimits(ServeScope); err != nil || len(rows) != 0 {
		t.Errorf("LocalLimits of the other scope = %+v, %v, want none", rows, err)
	}
	if rows, err := d.Limits(""); err != nil || len(rows) != 0 {
		t.Errorf("Limits = %+v, %v, want none", rows, err)
	}
}

// TestAnUnreadableLimitTableIsAnError pins that a read that failed never passes for a
// scope with no limits.
func TestAnUnreadableLimitTableIsAnError(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	execRaw(t, d, "DROP TABLE usage_limit")
	execRaw(t, d.Private(), "DROP TABLE local_limit")
	if _, err := d.Limits(""); err == nil {
		t.Error("Limits without its table = nil, want an error")
	}
	if _, err := d.LocalLimits(""); err == nil {
		t.Error("LocalLimits without its table = nil, want an error")
	}
	if err := d.Tx(func(tx *Tx) error { _, err := tx.LimitValue("", "x"); return err }); err == nil {
		t.Error("LimitValue without its table = nil, want an error")
	}
	if err := d.Private().Tx(func(tx *Tx) error { return tx.LocalLimitPut("", "x", []byte(`[]`)) }); err == nil {
		t.Error("LocalLimitPut without its table = nil, want an error")
	}
}
