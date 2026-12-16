package serve

import (
	"errors"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/keys"
)

func testSecretStore(t *testing.T) SecretStore {
	t.Helper()
	return SecretStore{DB: testServeDB(t)}
}

func TestInitTLSAndLoad(t *testing.T) {
	secrets := testSecretStore(t)
	now := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
	hosts := []string{"example.com", "10.0.0.1"}

	fp, err := InitTLS(secrets, hosts, now)
	if err != nil {
		t.Fatalf("InitTLS: %v", err)
	}
	if fp == "" {
		t.Fatal("expected non-empty fingerprint")
	}

	keyPEM, ok, err := secrets.SecretGet(tlsKeySecret)
	if err != nil || !ok || len(keyPEM) == 0 {
		t.Fatalf("serve.tls.key secret = (len %d, ok %v, err %v), want present", len(keyPEM), ok, err)
	}
	crtPEM, ok, err := secrets.SecretGet(tlsCertSecret)
	if err != nil || !ok || len(crtPEM) == 0 {
		t.Fatalf("serve.tls.cert secret = (len %d, ok %v, err %v), want present", len(crtPEM), ok, err)
	}

	cert, err := LoadTLS(secrets)
	if err != nil {
		t.Fatalf("LoadTLS: %v", err)
	}
	if cert.Leaf == nil {
		t.Fatal("cert.Leaf is nil")
	}

	if err := cert.Leaf.VerifyHostname("example.com"); err != nil {
		t.Errorf("the certificate is not for the host it was asked for: %v", err)
	}
	if !cert.Leaf.NotBefore.Equal(now) {
		t.Errorf("NotBefore = %v, want %v", cert.Leaf.NotBefore, now)
	}

	certFP, err := Fingerprint(secrets)
	if err != nil {
		t.Fatalf("Fingerprint: %v", err)
	}
	leafFP := keys.Fingerprint(cert.Leaf.Raw)
	if certFP != leafFP {
		t.Errorf("Fingerprint = %q, keys.Fingerprint(leaf.Raw) = %q", certFP, leafFP)
	}
	if fp != leafFP {
		t.Errorf("InitTLS returned fp = %q, want %q", fp, leafFP)
	}
}

func TestInitTLSRefusesOverwrite(t *testing.T) {
	secrets := testSecretStore(t)
	now := time.Now()

	if _, err := InitTLS(secrets, nil, now); err != nil {
		t.Fatalf("first InitTLS: %v", err)
	}

	if _, err := InitTLS(secrets, nil, now); !errors.Is(err, ErrTLSExists) {
		t.Fatalf("second InitTLS err = %v, want ErrTLSExists", err)
	}
}
