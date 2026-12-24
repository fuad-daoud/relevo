package serve

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// TestTheServerKeyIsOnlyInThePrivateDatabase pins where the TLS identity goes: what
// InitTLS makes reads back through the same store, and no byte of the key is in
// the shared database, which is the one a machine shows to others.
func TestTheServerKeyIsOnlyInThePrivateDatabase(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "01MACHINE"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	secrets := SecretStore{DB: d}

	if _, err := Fingerprint(secrets); !errors.Is(err, ErrNoCertificate) {
		t.Fatalf("Fingerprint with no certificate = %v, want ErrNoCertificate", err)
	}
	want, err := InitTLS(secrets, []string{"127.0.0.1"}, time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("InitTLS: %v", err)
	}
	if got, err := Fingerprint(secrets); err != nil || got != want {
		t.Errorf("Fingerprint = %q, %v, want %q", got, err, want)
	}
	if loaded, err := LoadTLS(secrets); err != nil || len(loaded.Certificate) == 0 {
		t.Errorf("LoadTLS = %d certificates, %v, want the one InitTLS made", len(loaded.Certificate), err)
	}

	var rows int
	if err := dbtest.RawOpen(t, db.PrivatePath(d.Dir())).QueryRow(`SELECT count(*) FROM secret WHERE name IN (?, ?)`,
		tlsKeySecret, tlsCertSecret).Scan(&rows); err != nil || rows != 2 {
		t.Errorf("private secrets = %d, %v, want the key and the certificate", rows, err)
	}
	if err := dbtest.RawOpen(t, db.SharedPath(d.Dir())).QueryRow(`SELECT count(*) FROM secret`).Scan(&rows); err == nil {
		t.Error("the shared database has a secret table")
	}
}

// TestInitTLSTakesItsKeyBackWhenTheCertificateFails pins that a half-made identity
// is not left behind: with the key there, every later InitTLS refuses.
func TestInitTLSTakesItsKeyBackWhenTheCertificateFails(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "01MACHINE"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	raw := dbtest.RawOpen(t, db.PrivatePath(d.Dir()))
	if _, err := raw.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON secret WHEN NEW.name = '` + tlsCertSecret +
		`' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatalf("add the trigger: %v", err)
	}
	if _, err := InitTLS(SecretStore{DB: d}, nil, time.Now()); err == nil {
		t.Fatal("InitTLS = nil, want the refused certificate")
	}
	if _, ok, err := d.SecretGet(tlsKeySecret); err != nil || ok {
		t.Errorf("the key is stored = %v, %v after a failed InitTLS, want it taken back", ok, err)
	}
}
