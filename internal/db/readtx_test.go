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
	path := filepath.Join(t.TempDir(), "relevo.db")
	d := directOpen(t, path, Options{BeginRetry: shortWait})
	other := directOpen(t, path, Options{BeginRetry: 30 * time.Second})
	put := func(body string) error {
		return other.Tx(func(tx *Tx) error {
			if err := tx.ConfigLocalPut("policy", []byte(body), time.Now()); err != nil {
				return err
			}
			return tx.ConfigPut("policy", []byte(body), time.Now())
		})
	}
	if err := put(`{"n":1}`); err != nil {
		t.Fatalf("put: %v", err)
	}

	err := d.ReadTx(func(tx *ReadTx) error {
		first, _, err := tx.ConfigGet("policy")
		if err != nil {
			return err
		}
		if err := put(`{"n":2}`); err != nil {
			t.Errorf("a write beside an open snapshot: %v", err)
		}
		release := holdTurn(t, path)
		defer release()
		keys, err := tx.ConfigLocalKeys("policy")
		if err != nil || len(keys) != 1 {
			t.Errorf("ConfigLocalKeys = %v, %v, want one key", keys, err)
		}
		second, _, err := tx.ConfigLocalGet("policy")
		if err != nil || string(second) != string(first) {
			t.Errorf("the snapshot reads %s, %v after %s, want one state", second, err, first)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ReadTx: %v", err)
	}
	body, _, err := d.ConfigGet("policy")
	if err != nil || string(body) != `{"n":2}` {
		t.Errorf("the next read = %s, %v, want the later state", body, err)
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

func TestReadTxRefusesWhatItCannotRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	seedNewerSchema(t, path)
	newer := directOpen(t, path, Options{})
	if err := newer.ReadTx(func(*ReadTx) error { return nil }); !errors.Is(err, ErrNewerSchema) {
		t.Errorf("ReadTx on a newer schema = %v, want ErrNewerSchema", err)
	}
	closed := directOpenTestDB(t)
	if err := closed.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := closed.ReadTx(func(*ReadTx) error { return nil }); err == nil {
		t.Error("ReadTx on a closed database = nil, want its error")
	}
}
