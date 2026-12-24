package keys

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"testing"
	"time"
)

func makeCert(t *testing.T, hosts []string, now time.Time) (Certificate, *x509.Certificate) {
	t.Helper()
	made, err := SelfSigned(hosts, now)
	if err != nil {
		t.Fatalf("SelfSigned: %v", err)
	}
	pair, err := tls.X509KeyPair(made.CertPEM, made.KeyPEM)
	if err != nil {
		t.Fatalf("the certificate and the key do not fit together: %v", err)
	}
	if got, want := Fingerprint(made.DER), Fingerprint(pair.Certificate[0]); got != want {
		t.Errorf("fingerprint of DER = %s, want the one of the certificate a server presents, %s", got, want)
	}
	leaf, err := x509.ParseCertificate(made.DER)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	return made, leaf
}

// TestSelfSignedNamesEveryHostOnce pins the names a client may dial: each host asked
// for, localhost, 127.0.0.1 and this machine's own name, with an address kept as an
// address and no name twice.
func TestSelfSignedNamesEveryHostOnce(t *testing.T) {
	t.Parallel()
	_, leaf := makeCert(t, []string{"example.com", "", "10.0.0.1", "localhost", "example.com", "10.0.0.1"}, time.Now())

	names := []string{"example.com", "localhost", "10.0.0.1", "127.0.0.1"}
	if hn, err := os.Hostname(); err == nil && hn != "" {
		names = append(names, hn)
	}
	for _, name := range names {
		if err := leaf.VerifyHostname(name); err != nil {
			t.Errorf("the certificate is not valid for %s: %v", name, err)
		}
	}
	seen := map[string]int{}
	for _, name := range leaf.DNSNames {
		seen[name]++
	}
	for _, ip := range leaf.IPAddresses {
		seen[ip.String()]++
	}
	for name, n := range seen {
		if n != 1 || name == "" {
			t.Errorf("name %q appears %d times, want each host once", name, n)
		}
	}
	for _, name := range leaf.DNSNames {
		if name == "10.0.0.1" || name == "127.0.0.1" {
			t.Errorf("the address %s is stored as a name, so no client dialling it would match", name)
		}
	}
}

// TestSelfSignedLastsTenYears pins the lifetime: a client pins the fingerprint, so
// a certificate that ran out would cut every client off at once.
func TestSelfSignedLastsTenYears(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)
	first, leaf := makeCert(t, nil, now)
	if !leaf.NotBefore.Equal(now) || !leaf.NotAfter.Equal(now.AddDate(10, 0, 0)) {
		t.Errorf("valid from %v to %v, want ten years from %v", leaf.NotBefore, leaf.NotAfter, now)
	}
	if second, _ := makeCert(t, nil, now); Fingerprint(first.DER) == Fingerprint(second.DER) {
		t.Error("two servers got the same certificate")
	}
}

func TestFingerprintShape(t *testing.T) {
	t.Parallel()
	const want = "sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := Fingerprint([]byte("abc")); got != want {
		t.Errorf("Fingerprint(abc) = %s, want %s", got, want)
	}
}
