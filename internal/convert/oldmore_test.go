package convert

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
)

// keptNowhere are the old columns no new store has a word of. Every table of
// droppedTables is as well.
var keptNowhere = []string{
	// Nothing reads them, and the report counts them.
	"round_file.sealed_at", "transcript.ts",
	// Nothing refers to them: they only told one row from the next.
	"event.id", "artifact.id", "transcript.id",
	// They follow from the contents, which are compared. The report names the files
	// whose hash was another.
	"artifact.bytes", "artifact.sha256", "round_file.bytes", "round_file.sha256",
	// The schema holds it at 1.
	"config_meta.id",
}

// TestEveryOldColumnIsLookedAt changes one value at a time in the old files after the
// stores were built. A column of which no change is seen is one whose loss would not be
// seen either. Not every row counts: some are dropped by a rule.
func TestEveryOldColumnIsLookedAt(t *testing.T) {
	made, dir := compared(t)
	var mu sync.Mutex
	seen := map[string]bool{}
	eachOldTable(t, made, func(t *testing.T, root, name string, table oldTable) {
		path := filepath.Join(root, name)
		whole, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, col := range table.cols {
			key, found := table.name+"."+col, slices.Contains(keptNowhere, table.name+"."+col)
			for row := 0; !found && alter(t, path, otherValue(table.name, col, row)); row++ {
				differences, err := compareOnce(root, dir)
				found = err != nil || len(differences) > 0
				if err := os.WriteFile(path, whole, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			mu.Lock()
			seen[key] = seen[key] || found
			mu.Unlock()
		}
	})
	for _, col := range slices.Sorted(maps.Keys(seen)) {
		if !seen[col] {
			t.Errorf("no change of %s is seen", col)
		}
	}
}

// otherValue is the statement that changes col in the row-th row that has a value there.
func otherValue(table, col string, row int) string {
	return fmt.Sprintf(`UPDATE "%[1]s" SET "%[2]s" = CASE
		WHEN typeof("%[2]s") = 'integer' THEN "%[2]s" + 1000
		WHEN typeof("%[2]s") = 'real' THEN "%[2]s" + 1
		WHEN typeof("%[2]s") = 'blob' THEN CAST('other' AS BLOB)
		WHEN "%[2]s" LIKE '20__-%%Z' THEN '2031' || substr("%[2]s", 5)
		WHEN "%[2]s" LIKE '{_%%' THEN '{"added":1,' || substr("%[2]s", 2)
		ELSE "%[2]s" || '1' END
		WHERE rowid = (SELECT rowid FROM "%[1]s" WHERE "%[2]s" IS NOT NULL AND CAST("%[2]s" AS TEXT) != '' ORDER BY rowid LIMIT 1 OFFSET %[3]d)`, table, col, row)
}

// compared converts everything as far as the comparison: the finished stores also have a
// mark and a list of changes, which the old data has not. What is left has no difference.
func compared(t *testing.T) (root, dir string) {
	t.Helper()
	root = fixture(t, everything(t))
	enough := errors.New("compared")
	built, _, err := convertTo(t, root, func(step string) error {
		if step == StepCompared {
			return enough
		}
		return nil
	})
	if !errors.Is(err, enough) {
		t.Fatal(err)
	}
	dir = filepath.Join(t.TempDir(), filepath.Base(built)) // so that root is the old data alone
	if err := os.Rename(built, dir); err != nil {
		t.Fatal(err)
	}
	if found, err := compareOnce(root, dir); err != nil || len(found) != 0 {
		t.Fatal(found, err)
	}
	return root, dir
}

func compareOnce(root, dir string) ([]Difference, error) {
	old, err := openOld(context.Background(), root)
	if err != nil {
		return nil, err
	}
	defer old.close()
	return Compare(context.Background(), old, dir, filepath.Join(root, "serve"))
}

// alter runs a statement on an old file and leaves nothing beside it. It reports
// whether it changed a row: the old schema refuses some values.
func alter(t *testing.T, path, statement string) bool {
	t.Helper()
	pool, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	res, err := pool.Exec(statement)
	refused := func(why string) bool { return strings.Contains(err.Error(), why) }
	if err != nil && !slices.ContainsFunc([]string{"constraint", "datatype mismatch", "cannot hold BLOB"}, refused) {
		t.Fatalf("%s: %v", statement, err)
	}
	var n int64
	if err == nil {
		if n, err = res.RowsAffected(); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

// stray adds a copy of a row of table with other values in it.
func stray(table, set string) string {
	return fmt.Sprintf(`CREATE TEMP TABLE one AS SELECT * FROM %[1]s LIMIT 1; UPDATE one SET %[2]s; INSERT INTO %[1]s SELECT * FROM one`, table, set)
}

// TestWhatOnlyTheOldFilesHaveIsADifference adds to the old files after the stores were
// built.
func TestWhatOnlyTheOldFilesHaveIsADifference(t *testing.T) {
	root, dir := compared(t)
	for statement, want := range map[string]string{
		"CREATE TABLE mystery AS SELECT 1 AS a":                                              "mystery",
		stray("kv", "key = 'who.knows'"):                                                     "who.knows",
		stray("artifact", "id = 'ar-new', round_id = 'none'"):                                "ar-new",
		stray("transcript", "id = 'tl-new', owner_id = 'none'"):                              "none",
		stray("round_file", "record_id = 'none'"):                                            "none",
		stray("binding_event", "record_id = 'none'"):                                         "none",
		stray("event", "id = 'e-new', binding_id = 'none'"):                                  "none",
		stray("round", "id = 'r-new', binding_id = 'none'"):                                  "none",
		stray("chain_event", "chain_id = 'none'"):                                            "none",
		`DELETE FROM binding_record WHERE id = 'rec-bare'`:                                   "rec-bare",
		`DELETE FROM repo WHERE id = 'repo-old'`:                                             "project",
		`DELETE FROM mastermind WHERE id = 'mm-2'`:                                           "mm-2",
		`UPDATE binding_event SET entry_json = '[' WHERE record_id = 'rec-full' AND seq = 1`: "entry_json",
	} {
		path := filepath.Join(root, oldfixture.SharedFile)
		if want == "who.knows" {
			path = filepath.Join(root, oldfixture.LocalFile)
		}
		whole, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		write(t, path, statement)
		found, err := compareOnce(root, dir)
		if text := fmt.Sprint(found, err); !strings.Contains(text, want) {
			t.Errorf("after %s: %s", statement, text)
		}
		if err := os.WriteFile(path, whole, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
