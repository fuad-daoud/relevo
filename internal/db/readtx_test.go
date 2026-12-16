package db

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestReadTxIsOneSnapshotAndWaitsForNoWriter reads around another writer's commit
// while a third process holds the turn to write.
func TestReadTxIsOneSnapshotAndWaitsForNoWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stores")
	d := directOpen(t, path, Options{Busy: shortWait})
	other := directOpen(t, path, Options{Busy: 30 * time.Second})
	put := func(body string) error {
		return other.Tx(func(tx *Tx) error {
			if err := tx.SettingLocalPut("policy", []byte(body), time.Now()); err != nil {
				return err
			}
			return tx.SettingPut(Setting{Key: "policy", Value: []byte(body)})
		})
	}
	if err := put(`{"n":1}`); err != nil {
		t.Fatalf("put: %v", err)
	}

	err := d.ReadTx(func(tx *ReadTx) error {
		rows, err := tx.Settings(false)
		if err != nil || len(rows) != 1 {
			t.Fatalf("Settings = %v, %v, want one row", rows, err)
		}
		first := rows[0].Value
		if err := put(`{"n":2}`); err != nil {
			t.Errorf("a write beside an open snapshot: %v", err)
		}
		release := holdTurn(t, path)
		defer release()
		keys, err := tx.SettingLocalKeys("policy")
		if err != nil || len(keys) != 1 {
			t.Errorf("SettingLocalKeys = %v, %v, want one key", keys, err)
		}
		second, _, err := tx.SettingLocalGet("policy")
		if err != nil || string(second) != string(first) {
			t.Errorf("the snapshot reads %s, %v after %s, want one state", second, err, first)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ReadTx: %v", err)
	}
	rows, err := d.Settings(false)
	if err != nil || len(rows) != 1 || string(rows[0].Value) != `{"n":2}` {
		t.Errorf("the next read = %v, %v, want the later state", rows, err)
	}
}

// TestReadTxGivesItsConnectionBack pins every way out: a connection that kept the
// snapshot would fail the next transaction that gets it.
func TestReadTxGivesItsConnectionBack(t *testing.T) {
	d := directOpenTestDB(t)
	d.sqlDB.SetMaxOpenConns(1)
	errWork := errors.New("the work failed")
	if err := d.ReadTx(func(*ReadTx) error { return nil }); err != nil {
		t.Errorf("ReadTx = %v, want nil", err)
	}
	requirePooledConnBegins(t, d)
	if err := d.ReadTx(func(*ReadTx) error { return errWork }); !errors.Is(err, errWork) {
		t.Errorf("ReadTx = %v, want the callback's error", err)
	}
	requirePooledConnBegins(t, d)
	func() {
		defer func() { _ = recover() }()
		_ = d.ReadTx(func(*ReadTx) error { panic("the callback broke") })
	}()
	requirePooledConnBegins(t, d)
}

func TestReadTxReportsADatabaseItCannotRead(t *testing.T) {
	closed := directOpenTestDB(t)
	if err := closed.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := closed.ReadTx(func(*ReadTx) error { return nil }); err == nil {
		t.Error("ReadTx on a closed database = nil, want its error")
	}
}
