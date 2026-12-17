package db_test

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// TestEachFactIsInOneFile pins where a write lands, whichever of the two
// handles makes it: a session's answers, a kv row and a secret in the private
// file with a binding's live document, and the binding in the shared one. A fact in
// the wrong file would leave this machine, or stay here, against what it is.
func TestEachFactIsInOneFile(t *testing.T) {
	now := time.Now().UTC()
	for name, pick := range map[string]func(d *db.DB) *db.DB{
		"the stores handle":  func(d *db.DB) *db.DB { return d },
		"the private handle": (*db.DB).Private,
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "stores")
			d, err := db.Open(dir, db.Options{Machine: "01MACHINE"})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			t.Cleanup(func() { _ = d.Close() })
			h := pick(d)

			binding := db.Binding{ID: "b1", Name: "api", State: "active", Doc: "{}", CreatedAt: now}
			for what, err := range map[string]error{
				"SetSessionConsent": h.SetSessionConsent("claude", "ses_abc", db.ConsentYes, now),
				"SetSessionTold":    h.SetSessionTold("claude", "ses_abc", "token-1", now),
				"KVPut":             h.KVPut("live/x", []byte(`{}`)),
				"SecretPut":         db.SecretStore{DB: h}.SecretPut("key", []byte("v"), now),
				"LiveUpdate":        h.LiveUpdate("b1", func(string) (string, error) { return `{"pid":1}`, nil }),
				"BindingSave": d.Tx(func(tx *db.Tx) error {
					return tx.BindingSave(db.BindingWrite{Binding: binding})
				}),
			} {
				if err != nil {
					t.Fatalf("%s: %v", what, err)
				}
			}

			if got, err := h.SessionConsent("claude", "ses_abc"); err != nil || got != db.ConsentYes {
				t.Errorf("SessionConsent = %q, %v, want yes", got, err)
			}
			if told, ok, err := h.SessionTold("claude", "ses_abc"); err != nil || !ok || told != "token-1" {
				t.Errorf("SessionTold = %q, %t, %v, want token-1", told, ok, err)
			}
			if got, err := h.LiveGet("b1"); err != nil || got != `{"pid":1}` {
				t.Errorf("LiveGet = %q, %v, want the saved document", got, err)
			}
			for file, want := range map[string][]string{
				db.SharedPath(dir):  {"binding", "entry", "list", "store_meta"},
				db.PrivatePath(dir): {"kv", "live", "secret", "session_consent"},
			} {
				if got := filledTables(t, file); !slices.Equal(got, want) {
					t.Errorf("%s has rows in %v, want %v", filepath.Base(file), got, want)
				}
			}
			if err := h.ClearSessionConsent("claude", "ses_abc"); err != nil {
				t.Fatalf("ClearSessionConsent: %v", err)
			}
			if got, err := h.SessionConsent("claude", "ses_abc"); err != nil || got != db.ConsentUnset {
				t.Errorf("SessionConsent after clear = %q, %v, want unset", got, err)
			}
		})
	}
}

// filledTables names the tables of one file that hold rows a test wrote, so
// without those every new file starts with.
func filledTables(t *testing.T, path string) []string {
	t.Helper()
	raw, err := db.OpenRaw(path)
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	defer func() { _ = raw.Close() }()
	rows, err := raw.Query(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		t.Fatalf("list the tables: %v", err)
	}
	var names, out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		names = append(names, name)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("list the tables: %v", err)
	}
	for _, name := range names {
		if name == "machine" {
			continue
		}
		var n int
		if err := raw.QueryRow(`SELECT count(*) FROM "` + name + `"`).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", name, err)
		}
		if n > 0 {
			out = append(out, name)
		}
	}
	return out
}
