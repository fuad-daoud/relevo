package serve

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/keys"
)

var ErrTLSExists = errors.New("server key or certificate already exists")

var ErrNoCertificate = errors.New("no server certificate")

const (
	tlsKeySecret  = "serve.tls.key"
	tlsCertSecret = "serve.tls.cert"
)

// SecretStore is the secret surface the TLS helpers read and write: the DB's
// table. Its methods bind the machine-local file beside DB rather than DB
// itself, so every literal that names a shared handle still reads this
// machine's certificate out of the local file after the split.
type SecretStore struct {
	DB *db.DB
}

func (s SecretStore) store() *db.DB { return s.DB.LocalOrSelf() }

func (s SecretStore) SecretGet(name string) ([]byte, bool, error) {
	if s.DB == nil {
		return nil, false, nil
	}
	return s.store().SecretGet(name)
}

func (s SecretStore) SecretPut(name string, value []byte, now time.Time) error {
	return s.store().Tx(func(t *db.Tx) error { return t.SecretPut(name, value, now) })
}

func Fingerprint(secrets SecretStore) (string, error) {
	data, ok, err := secrets.SecretGet(tlsCertSecret)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ErrNoCertificate
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return "", errors.New("no PEM certificate found")
	}
	return keys.Fingerprint(block.Bytes), nil
}

// InitTLS generates a server key and self-signed certificate into the secrets;
// if either is already set it returns ErrTLSExists without modifying either.
func InitTLS(secrets SecretStore, hosts []string, now time.Time) (string, error) {
	if _, ok, err := secrets.SecretGet(tlsKeySecret); err != nil {
		return "", err
	} else if ok {
		return "", ErrTLSExists
	}
	if _, ok, err := secrets.SecretGet(tlsCertSecret); err != nil {
		return "", err
	} else if ok {
		return "", ErrTLSExists
	}

	cert, err := keys.SelfSigned(hosts, now)
	if err != nil {
		return "", err
	}

	if err := secrets.SecretPut(tlsKeySecret, cert.KeyPEM, now); err != nil {
		return "", err
	}
	if err := secrets.SecretPut(tlsCertSecret, cert.CertPEM, now); err != nil {
		_ = secrets.store().Tx(func(t *db.Tx) error { return t.SecretDelete(tlsKeySecret) })
		return "", err
	}

	return keys.Fingerprint(cert.DER), nil
}

// LoadTLS loads the server TLS certificate and key from the secrets, populating
// Leaf on the returned tls.Certificate.
func LoadTLS(secrets SecretStore) (tls.Certificate, error) {
	certPEM, ok, err := secrets.SecretGet(tlsCertSecret)
	if err != nil {
		return tls.Certificate{}, err
	}
	if !ok {
		return tls.Certificate{}, errors.New("no server certificate")
	}
	keyPEM, ok, err := secrets.SecretGet(tlsKeySecret)
	if err != nil {
		return tls.Certificate{}, err
	}
	if !ok {
		return tls.Certificate{}, errors.New("no server key")
	}

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, err
	}
	if len(cert.Certificate) > 0 {
		cert.Leaf, err = x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return tls.Certificate{}, err
		}
	}
	return cert, nil
}
