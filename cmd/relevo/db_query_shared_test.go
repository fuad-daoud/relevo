package main

import (
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// seedPrivateRows stores a credential and a machine's own row where a verb would.
func seedPrivateRows(t *testing.T) {
	t.Helper()
	d, err := openDBDirect(machineRoot())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Private().Tx(func(tx *db.Tx) error {
		return tx.SecretPut("client.key", []byte("hunter2"), time.Now().UTC())
	}); err != nil {
		t.Fatalf("store a secret: %v", err)
	}
	if err := d.KVPut("serve.daemon", []byte(`{"pid":4242}`)); err != nil {
		t.Fatalf("store a row: %v", err)
	}
}

// TestDBQueryNeverReachesThePrivateDatabase pins that `db query` reads the shared
// database and no statement reaches the other one: the private tables have no
// name there, and a statement may not attach a file to reach them by path.
func TestDBQueryNeverReachesThePrivateDatabase(t *testing.T) {
	seedQueryRoot(t)
	seedPrivateRows(t)

	out := mustRun(t, "db", "query", `SELECT file FROM pragma_database_list`, "--json")
	if !strings.Contains(out, "shared.db") || strings.Contains(out, "private.db") {
		t.Errorf("the query's databases = %s, want the shared one alone", out)
	}
	for _, stmt := range []string{
		`SELECT name FROM secret`,
		`SELECT key FROM kv`,
		`SELECT * FROM private.secret`,
		`ATTACH '` + db.PrivatePath(db.StoresDir(machineRoot())) + `' AS private`,
	} {
		stdout, _, err := captureOutput(t, func() error { return run([]string{"db", "query", stmt, "--json"}) })
		if err == nil {
			t.Errorf("%s answered %s, want a refusal", stmt, stdout)
		}
	}
}

// TestDBQueryOnAMachineWithNoStoresMakesNone pins that the read makes nothing.
func TestDBQueryOnAMachineWithNoStoresMakesNone(t *testing.T) {
	root := verbHome(t)
	_, _, err := captureOutput(t, func() error { return run([]string{"db", "query", "SELECT 1"}) })
	_ = requireCLIError(t, err, codeRefused, "")
	if fileExists(root) {
		t.Errorf("%s exists after a query, want nothing made", root)
	}
}
