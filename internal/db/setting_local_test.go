package db

import (
	"reflect"
	"testing"
	"time"
)

// The machine-local config layer: one row per key, keyed so a caller can read
// every override of one section without reading the others.

func TestSettingLocalRoundTripsAPatchPerKey(t *testing.T) {
	t.Parallel()

	d := directOpenTestDB(t)
	t.Cleanup(func() { _ = d.Close() })
	now := time.Now().UTC()

	const patch = `{"config_dir":"/tmp/x"}`
	if err := d.Tx(func(tx *Tx) error {
		if _, ok, err := tx.SettingLocalGet("accounts/work"); err != nil {
			return err
		} else if ok {
			return errUnstoredOverride
		}
		if err := tx.SettingLocalPut("accounts/work", []byte(patch), now); err != nil {
			return err
		}
		if err := tx.SettingLocalPut("accounts/side", []byte(`{}`), now); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed the local layer: %v", err)
	}

	got, ok, err := d.SettingLocalGet("accounts/work")
	if err != nil || !ok {
		t.Fatalf("SettingLocalGet = %q, %t, %v; want the stored patch", got, ok, err)
	}
	if string(got) != patch {
		t.Errorf("SettingLocalGet = %q, want %q", got, patch)
	}

	// The prefix is what lets a section read its own overrides back without
	// seeing another's, so it has to match on a separator and not on a name
	// that merely starts the same way.
	keys, err := d.SettingLocalKeys("accounts/")
	if err != nil {
		t.Fatalf("SettingLocalKeys: %v", err)
	}
	if want := []string{"accounts/side", "accounts/work"}; !reflect.DeepEqual(keys, want) {
		t.Errorf("SettingLocalKeys = %v, want %v", keys, want)
	}
	if err := d.Tx(func(tx *Tx) error {
		inTx, err := tx.SettingLocalKeys("accounts/")
		if !reflect.DeepEqual(inTx, keys) {
			t.Errorf("SettingLocalKeys in a transaction = %v, want %v", inTx, keys)
		}
		return err
	}); err != nil {
		t.Fatalf("SettingLocalKeys in a transaction: %v", err)
	}
	if keys, err := d.SettingLocalKeys("polic"); err != nil || len(keys) != 0 {
		t.Errorf("SettingLocalKeys(polic) = %v, %v; want none", keys, err)
	}

	if err := d.Tx(func(tx *Tx) error { return tx.SettingLocalDelete("accounts/work") }); err != nil {
		t.Fatalf("SettingLocalDelete: %v", err)
	}
	if _, ok, err := d.SettingLocalGet("accounts/work"); err != nil || ok {
		t.Errorf("SettingLocalGet after delete = present %t, err %v; want absent", ok, err)
	}
}

// TestSettingLocalWritesBumpConfigVersion pins the reload gate's contract at the
// row level: every write to the machine-local layer moves ConfigVersion,
// the one counter both refreshers compare per tick, so the next Refresh sees a
// --local change; reads of the same layer leave the counter where it stands, so
// an unchanged tick stays one cheap query.
func TestSettingLocalWritesBumpConfigVersion(t *testing.T) {
	t.Parallel()

	d := directOpenTestDB(t)
	t.Cleanup(func() { _ = d.Close() })
	now := time.Now().UTC()

	version := func() int64 {
		v, err := d.ConfigVersion()
		if err != nil {
			t.Fatalf("ConfigVersion: %v", err)
		}
		return v
	}
	v0 := version()

	if err := d.Tx(func(tx *Tx) error {
		return tx.SettingLocalPut("accounts/work", []byte(`{"config_dir":"/tmp/x"}`), now)
	}); err != nil {
		t.Fatalf("SettingLocalPut: %v", err)
	}
	v1 := version()
	if v1 <= v0 {
		t.Errorf("version after SettingLocalPut = %d, want > %d: a local write must move the reload counter", v1, v0)
	}

	// Reading the local layer is not writing it: the counter stands, which is
	// what lets a quiet tick skip the full config load.
	if patch, ok, err := d.SettingLocalGet("accounts/work"); err != nil || !ok || len(patch) == 0 {
		t.Fatalf("SettingLocalGet = %q, %t, %v; want the stored patch", patch, ok, err)
	}
	if keys, err := d.SettingLocalKeys("accounts/"); err != nil || len(keys) != 1 {
		t.Fatalf("SettingLocalKeys = %v, %v; want the one stored key", keys, err)
	}
	if v := version(); v != v1 {
		t.Errorf("version after no-op reads = %d, want %d unchanged", v, v1)
	}

	// A delete of a stored key moves it like any other local write.
	if err := d.Tx(func(tx *Tx) error { return tx.SettingLocalDelete("accounts/work") }); err != nil {
		t.Fatalf("SettingLocalDelete: %v", err)
	}
	v2 := version()
	if v2 <= v1 {
		t.Errorf("version after SettingLocalDelete = %d, want > %d", v2, v1)
	}
}

var errUnstoredOverride = &overrideError{}

type overrideError struct{}

func (*overrideError) Error() string { return "that key already has an override" }
