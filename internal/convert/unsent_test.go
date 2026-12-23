package convert

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
)

// TestUnsent writes the queues into the finished files, past the triggers. The old
// version's own migrations leave a signal for the settings in both files.
func TestUnsent(t *testing.T) {
	const (
		quiet    = `DELETE FROM shared_outbox`
		settings = `INSERT INTO shared_outbox (doc, dirtied_at) VALUES ('config', '2026-10-16T19:36:53.116Z')`
		edit     = `INSERT INTO shared_pending (origin, seq, entry, parked_at) VALUES ('other', 1, '{}', '2026-10-16T19:36:53.116Z')`
		project  = `INSERT INTO sync_outbox (tbl, pk, op) VALUES ('repo', '["r"]', 'insert')`
		seen     = `INSERT INTO sync_outbox (tbl, pk, op) VALUES ('installation', '["m"]', 'update')`
	)
	for name, tc := range map[string]struct {
		on            string
		shared, local []string
		oneFile       bool
		want          int
	}{
		"never on":                          {shared: []string{settings, project}, local: []string{settings}},
		"turned off":                        {on: "false", shared: []string{settings, project}, local: []string{settings}},
		"an edit not taken in, never on":    {local: []string{edit}, want: 1},
		"an edit in the file nobody reads":  {on: "true", shared: []string{edit}},
		"settings not sent":                 {on: "true", local: []string{settings}, want: 1},
		"settings in the file nobody reads": {on: "true", shared: []string{settings}},
		"a row not sent":                    {on: "true", shared: []string{project}, want: 1},
		"a row in the file nobody sends":    {on: "true", local: []string{project}},
		"that a machine was seen":           {on: "true", shared: []string{seen}},
		"one file":                          {on: "true", shared: []string{edit, settings, project, seen}, oneFile: true, want: 3},
	} {
		spec := oldfixture.Spec{NoLocalFile: tc.oneFile, NotSplit: tc.oneFile}
		if tc.on != "" {
			spec.Shared = []oldfixture.Row{row("kv", fieldz{"key": syncOnKey, "value_json": tc.on, "updated_at": later(0)})}
		}
		root := fixture(t, spec)
		write(t, filepath.Join(root, oldfixture.SharedFile), strings.Join(append([]string{quiet}, tc.shared...), ";"))
		if !tc.oneFile {
			write(t, filepath.Join(root, oldfixture.LocalFile), strings.Join(append([]string{quiet}, tc.local...), ";"))
		}
		n, err := mustOpen(t, root).unsent(context.Background())
		if err != nil || n != tc.want {
			t.Errorf("%s: %d, %v, want %d", name, n, err, tc.want)
		}
	}
}

// TestWhatTheOldMigrationsQueueStopsNoConversion converts data on which cloud sync is on
// and that keeps what v0.27.3 itself put into its queues.
func TestWhatTheOldMigrationsQueueStopsNoConversion(t *testing.T) {
	s := everything(t)
	s.Shared = slices.DeleteFunc(s.Shared, func(r oldfixture.Row) bool { return r.Values["key"] == syncOnKey })
	s.Shared = append(s.Shared, row("kv", fieldz{"key": syncOnKey, "value_json": "true", "updated_at": later(0)}))
	root := stateRoot(t, s)
	write(t, filepath.Join(root, oldfixture.SharedFile), `INSERT OR IGNORE INTO shared_outbox (doc, dirtied_at) VALUES ('config', '2026-10-16T19:36:53.116Z')`)
	requireRuns(t, quick(root))
}
