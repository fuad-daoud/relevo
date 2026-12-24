package convert

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
)

// emptyRoot is where a state root will be. A child can hold the locks in it before the old
// data, which names the child, is made.
func emptyRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "relevo")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

// says is the row in which a process of the old version names itself.
func says(key string, pid int, started time.Time, root string) oldfixture.Row {
	return kvRow(key, fmt.Sprintf(`{"pid":%d,"started_at":%q,"root":%q,"version":"v0.27.3"}`, pid, started.Format(time.RFC3339Nano), root))
}

// oldData builds everything's data with rows more.
func oldData(t *testing.T, root string, more ...oldfixture.Row) {
	t.Helper()
	s := everything(t)
	for _, r := range more {
		s.Local = slices.DeleteFunc(s.Local, func(was oldfixture.Row) bool {
			return was.Table == r.Table && was.Values["key"] == r.Values["key"]
		})
		s.Local = append(s.Local, r)
	}
	s.KeepWAL = true
	oldfixture.Build(t, root, s)
}

// quick are options for a run that waits for nobody for long.
func quick(root string) Options {
	return Options{Root: root, Now: clock, stopLimit: 20 * time.Second, graceLimit: 300 * time.Millisecond}
}
