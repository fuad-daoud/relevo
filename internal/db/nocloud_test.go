package db

import (
	"strings"
	"testing"
)

// TestFreshSchemaHasNoCloudSyncObjects pins what a new database holds of cloud sync:
// no table or index of it, and no trigger at all, so a write costs its own row only.
func TestFreshSchemaHasNoCloudSyncObjects(t *testing.T) {
	d := openTestDB(t)
	objects := queryStrings(t, d, `SELECT type || ' ' || name || ' ' || tbl_name FROM sqlite_master ORDER BY name`)
	if len(objects) == 0 {
		t.Fatal("a new database has no schema to check")
	}
	for _, object := range objects {
		f := strings.Fields(object)
		kind, name, table := f[0], f[1], f[2]
		if kind == "trigger" {
			t.Errorf("trigger %s on %s", name, table)
		}
		for _, n := range []string{name, table} {
			if strings.HasPrefix(n, "sync_") || strings.HasPrefix(n, "shared_") || strings.HasPrefix(n, "turso_") {
				t.Errorf("%s %s belongs to cloud sync", kind, n)
			}
		}
	}
	if got := queryStrings(t, d, `SELECT name FROM sqlite_master WHERE name = 'config_write_stamp'`); len(got) != 1 {
		t.Error("config_write_stamp is gone, and the stamps of the settings with it")
	}
}
