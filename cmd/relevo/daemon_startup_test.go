package main

import (
	"bytes"
	"encoding/pem"
	"path/filepath"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// startupRuntime is the part of the daemon's runtime a start writes through,
// over the two database files of a fresh state root.
func startupRuntime(t *testing.T) (*relevo.Runtime, *db.DB) {
	t.Helper()
	root := t.TempDir()
	d, err := openDBDirect(filepath.Join(root, "relevo.db"))
	if err != nil {
		t.Fatalf("openDBDirect: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return &relevo.Runtime{DB: d, Store: store.NewShared(root, "", d), Config: config.Open(d)}, d
}

func TestDaemonStartupNamesThisInstallation(t *testing.T) {
	rt, d := startupRuntime(t)
	daemonStartupWrites(rt)

	inst, err := installation.Load(filepath.Dir(rt.Store.DBPath()))
	if err != nil {
		t.Fatalf("installation.Load: %v", err)
	}
	list, err := d.InstallationList()
	if err != nil {
		t.Fatalf("InstallationList: %v", err)
	}
	if len(list) != 1 || list[0].ID != inst.ID {
		t.Fatalf("installation rows = %+v, want the one of %s", list, inst.ID)
	}
}

func TestDaemonStartupRelabelsAStaleClientKey(t *testing.T) {
	rt, d := startupRuntime(t)
	kp, err := remote.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	current, err := remote.MarshalPrivate(kp)
	if err != nil {
		t.Fatalf("MarshalPrivate: %v", err)
	}
	block, _ := pem.Decode(current)
	stale := pem.EncodeToMemory(&pem.Block{Type: "RELAY ED25519 PRIVATE KEY", Bytes: block.Bytes}) // name-guard: legacy
	secrets := db.SecretStore{DB: d}
	if err := secrets.SecretPut(config.SecretClientKey, stale, time.Now()); err != nil {
		t.Fatalf("SecretPut: %v", err)
	}

	daemonStartupWrites(rt)

	got, ok, err := secrets.SecretGet(config.SecretClientKey)
	if err != nil || !ok {
		t.Fatalf("SecretGet = (%v, %v), want the key", ok, err)
	}
	if !bytes.Equal(got, current) {
		t.Errorf("the stored key kept its stale label:\n%s", got)
	}
}

// TestDaemonStartupWritesNothingWithoutAHandle pins the runtime of a database a
// newer relevo wrote: it has no handle, and a start must not reach for one.
func TestDaemonStartupWritesNothingWithoutAHandle(t *testing.T) {
	rt, d := startupRuntime(t)
	rt.DB = nil
	daemonStartupWrites(rt)

	list, err := d.InstallationList()
	if err != nil {
		t.Fatalf("InstallationList: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("installation rows = %+v, want none", list)
	}
}
