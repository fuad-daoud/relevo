package db

import (
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/hlc"
)

func putSettings(t *testing.T, d *DB, rows ...Setting) {
	t.Helper()
	if err := d.Tx(func(tx *Tx) error {
		for _, row := range rows {
			if err := tx.SettingPut(row); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("SettingPut: %v", err)
	}
}

func settingKeys(t *testing.T, d *DB, includeRemoved bool) []string {
	t.Helper()
	rows, err := d.Settings(includeRemoved)
	if err != nil {
		t.Fatalf("Settings: %v", err)
	}
	var keys []string
	for _, row := range rows {
		keys = append(keys, row.Key)
	}
	return keys
}

func TestSettingRoundTrip(t *testing.T) {
	d := openTestDB(t)
	if rows, err := d.Settings(true); err != nil || len(rows) != 0 {
		t.Fatalf("Settings of a fresh store = %v, %v, want none", rows, err)
	}

	want := Setting{
		Key: "accounts/work", Value: []byte(`{"name":"work"}`), Stamp: 7, Machine: "other-machine",
		UpdatedAt: time.Now().UTC().Truncate(time.Millisecond), Position: 3,
	}
	putSettings(t, d, want)
	rows, err := d.Settings(false)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Settings = %v, %v, want the one row", rows, err)
	}
	got := rows[0]
	if string(got.Value) != string(want.Value) || got.Stamp != want.Stamp || got.Machine != want.Machine ||
		!got.UpdatedAt.Equal(want.UpdatedAt) || got.Position != want.Position || got.Removed {
		t.Errorf("row = %+v, want %+v", got, want)
	}

	want.Value = []byte(`{"name":"work","provider":"p"}`)
	putSettings(t, d, want)
	if rows, _ := d.Settings(false); len(rows) != 1 || string(rows[0].Value) != string(want.Value) {
		t.Errorf("after a second put = %+v, want the one row with the new value", rows)
	}
}

func TestSettingPutFillsInThisMachine(t *testing.T) {
	d := directOpen(t, filepath.Join(t.TempDir(), "stores"), Options{Machine: "m1"})
	putSettings(t, d, Setting{Key: "policy", Value: []byte(`{}`)})
	rows, err := d.Settings(false)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Settings = %v, %v", rows, err)
	}
	if rows[0].Machine != "m1" {
		t.Errorf("machine = %q, want this one", rows[0].Machine)
	}
}

func TestRemovedSettingsAreReadOnlyWhenAskedFor(t *testing.T) {
	d := openTestDB(t)
	putSettings(t, d,
		Setting{Key: "repos/a", Value: []byte(`{}`), Stamp: 1},
		Setting{Key: "repos/b", Value: []byte(`{"gate":"x"}`), Stamp: 2, Removed: true})
	if got := settingKeys(t, d, false); len(got) != 1 || got[0] != "repos/a" {
		t.Errorf("Settings(false) = %v, want only the live one", got)
	}
	rows, err := d.Settings(true)
	if err != nil || len(rows) != 2 {
		t.Fatalf("Settings(true) = %v, %v, want both", rows, err)
	}
	if rows[1].Value != nil || rows[1].Stamp != 2 || !rows[1].Removed {
		t.Errorf("removed row = %+v, want its stamp and no value", rows[1])
	}
}

func TestSettingsComeInTheirPositions(t *testing.T) {
	d := openTestDB(t)
	putSettings(t, d,
		Setting{Key: "candidates/a", Value: []byte(`{}`), Position: 3},
		Setting{Key: "candidates/z", Value: []byte(`{}`), Position: 1},
		Setting{Key: "candidates/m", Value: []byte(`{}`), Position: 2},
		Setting{Key: "actors/y", Value: []byte(`{}`)},
		Setting{Key: "actors/b", Value: []byte(`{}`)})
	want := []string{"actors/b", "actors/y", "candidates/z", "candidates/m", "candidates/a"}
	got := settingKeys(t, d, false)
	if len(got) != len(want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("keys = %v, want %v", got, want)
		}
	}
}

func TestSettingPutRefusesARowItCannotHold(t *testing.T) {
	d := openTestDB(t)
	for name, row := range map[string]Setting{
		"a live setting without a value": {Key: "policy"},
		"a stamp over the column":        {Key: "policy", Value: []byte(`{}`), Stamp: hlc.Stamp(math.MaxInt64) + 1},
	} {
		if err := d.Tx(func(tx *Tx) error { return tx.SettingPut(row) }); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: SettingPut = %v, want ErrInvalid", name, err)
		}
	}
	if got := settingKeys(t, d, true); len(got) != 0 {
		t.Errorf("a refused row was stored: %v", got)
	}
}

func TestConfigVersionCountsWrites(t *testing.T) {
	d := openTestDB(t)
	if v, err := d.ConfigVersion(); err != nil || v != 0 {
		t.Fatalf("ConfigVersion of a fresh store = %d, %v, want 0", v, err)
	}
	for want := int64(1); want <= 3; want++ {
		if err := d.Tx(func(tx *Tx) error { return tx.ConfigVersionBump() }); err != nil {
			t.Fatalf("ConfigVersionBump: %v", err)
		}
		if v, err := d.ConfigVersion(); err != nil || v != want {
			t.Errorf("ConfigVersion = %d, %v, want %d", v, err, want)
		}
	}
	// The rows alone do not move it: the writer of a section counts once.
	putSettings(t, d, Setting{Key: "policy", Value: []byte(`{}`)})
	if v, err := d.ConfigVersion(); err != nil || v != 3 {
		t.Errorf("ConfigVersion after a row = %d, %v, want 3", v, err)
	}
}

// TestAnUnreadableConfigVersionIsAnError pins that a damaged counter is not taken
// for a fresh store, which would hide every later write from a running daemon.
func TestAnUnreadableConfigVersionIsAnError(t *testing.T) {
	d := openTestDB(t)
	if err := d.Tx(func(tx *Tx) error { return tx.MetaPut(configVersionKey, "many") }); err != nil {
		t.Fatalf("MetaPut: %v", err)
	}
	if _, err := d.ConfigVersion(); err == nil {
		t.Error("ConfigVersion = nil, want an error")
	}
	if err := d.Tx(func(tx *Tx) error { return tx.ConfigVersionBump() }); err == nil {
		t.Error("ConfigVersionBump = nil, want an error")
	}
}
