package db

import (
	"testing"
	"time"
)

func TestSecretRoundTrip(t *testing.T) {
	d := openTestDB(t)
	now := time.Now().UTC()

	if _, ok, err := d.SecretGet("client.key"); err != nil || ok {
		t.Fatalf("SecretGet absent = (_, %v, %v), want (_, false, nil)", ok, err)
	}

	value := []byte{0x00, 0xff, 0x10}
	if err := d.Private().Tx(func(tx *Tx) error { return tx.SecretPut("client.key", value, now) }); err != nil {
		t.Fatalf("SecretPut: %v", err)
	}
	got, ok, err := d.SecretGet("client.key")
	if err != nil || !ok {
		t.Fatalf("SecretGet = (_, %v, %v), want (_, true, nil)", ok, err)
	}
	if string(got) != string(value) {
		t.Errorf("SecretGet = %v, want %v", got, value)
	}

	if err := d.Private().Tx(func(tx *Tx) error { return tx.SecretPut("vendor.key", []byte("k"), now) }); err != nil {
		t.Fatalf("SecretPut vendor.key: %v", err)
	}
	names, err := d.SecretNames()
	if err != nil {
		t.Fatalf("SecretNames: %v", err)
	}
	if len(names) != 2 || names[0] != "client.key" || names[1] != "vendor.key" {
		t.Errorf("SecretNames = %v, want [client.key vendor.key]", names)
	}

	if err := d.Private().Tx(func(tx *Tx) error { return tx.SecretDelete("client.key") }); err != nil {
		t.Fatalf("SecretDelete: %v", err)
	}
	if _, ok, err := d.SecretGet("client.key"); err != nil || ok {
		t.Fatalf("SecretGet after delete = (_, %v, %v), want (_, false, nil)", ok, err)
	}
}
