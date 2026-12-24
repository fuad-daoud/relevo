package keys

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"time"
)

// Certificate is a server's certificate and the key it was made with.
type Certificate struct {
	CertPEM []byte
	KeyPEM  []byte
	// DER is the certificate alone, the bytes Fingerprint takes.
	DER []byte
}

// Fingerprint returns "sha256:" + lower-case hex of sha256(der).
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SelfSigned makes a key and a certificate for hosts, valid for ten years from now.
// localhost, 127.0.0.1 and this machine's host name are always among its names.
func SelfSigned(hosts []string, now time.Time) (Certificate, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Certificate{}, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return Certificate{}, err
	}
	serialNumberLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialNumberLimit)
	if err != nil {
		return Certificate{}, err
	}

	template := x509.Certificate{
		SerialNumber:          serialNumber,
		Subject:               pkix.Name{CommonName: "relevo serve"},
		NotBefore:             now,
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	addSANs(&template, hosts)

	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		return Certificate{}, err
	}
	return Certificate{
		CertPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		KeyPEM:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
		DER:     der,
	}, nil
}

func addSANs(t *x509.Certificate, hosts []string) {
	allHosts := append([]string(nil), hosts...)
	allHosts = append(allHosts, "localhost", "127.0.0.1")
	if hn, err := os.Hostname(); err == nil && hn != "" {
		allHosts = append(allHosts, hn)
	}

	dnsSeen := make(map[string]bool)
	ipSeen := make(map[string]bool)
	for _, h := range allHosts {
		if h == "" {
			continue
		}
		if ip := net.ParseIP(h); ip != nil {
			if s := ip.String(); !ipSeen[s] {
				ipSeen[s] = true
				t.IPAddresses = append(t.IPAddresses, ip)
			}
			continue
		}
		if !dnsSeen[h] {
			dnsSeen[h] = true
			t.DNSNames = append(t.DNSNames, h)
		}
	}
}
