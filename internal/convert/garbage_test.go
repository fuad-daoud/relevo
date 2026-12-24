package convert

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
)

// garbage is what no old version wrote into a column, as SQL. The first is half a
// document, and the second no UTF-8.
var garbage = []string{`'{"a":'`, `CAST(X'7BFF' AS TEXT)`, `NULL`, `X'6162'`, `'{"a":1}'`, `X'00FF'`, `'[1,"a"]'`, `-7`, `'word'`}

// TestGarbageIsNamedOrKept puts garbage in one value at a time, of another kind in each
// column. A conversion then either keeps it, and the comparison finds it, or stops and
// says where it is. The two halves never disagree about a value: that would be a fault
// of one of them, and the owner could not convert.
func TestGarbageIsNamedOrKept(t *testing.T) {
	eachOldTable(t, fixture(t, everything(t)), func(t *testing.T, root, name string, table oldTable) {
		path := filepath.Join(root, name)
		whole, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for i, col := range table.cols {
			value := garbage[(i+len(table.name))%len(garbage)]
			if !alter(t, path, fmt.Sprintf(`UPDATE "%[1]s" SET "%[2]s" = %[3]s WHERE rowid = (SELECT MIN(rowid) FROM "%[1]s" WHERE "%[2]s" IS NOT NULL)`, table.name, col, value)) {
				continue
			}
			dir := filepath.Join(root, ".new")
			_, err := Into(context.Background(), Options{Root: root, Now: clock}, dir)
			if err != nil && marked(t, dir) {
				t.Errorf("%s in %s: the stores are marked as whole: %v", value, col, err)
			}
			if errors.Is(err, ErrDifferent) {
				t.Errorf("%s in %s: %v", value, col, err)
			}
			if err := errors.Join(os.RemoveAll(dir), os.WriteFile(path, whole, 0o600)); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// eachOldTable runs fn for every table of both old files that something is kept of,
// each with a copy of made, and comes back when all are done.
func eachOldTable(t *testing.T, made string, fn func(t *testing.T, root, name string, table oldTable)) {
	t.Helper()
	t.Run("tables", func(t *testing.T) {
		for _, name := range []string{oldfixture.SharedFile, oldfixture.LocalFile} {
			for _, table := range oldTables {
				if slices.Contains(droppedTables, table.name) {
					continue
				}
				t.Run(name+"/"+table.name, func(t *testing.T) {
					t.Parallel()
					root := t.TempDir()
					if err := os.CopyFS(root, os.DirFS(made)); err != nil {
						t.Fatal(err)
					}
					fn(t, root, name, table)
				})
			}
		}
	})
}
