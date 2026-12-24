package dbtest

import (
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// TestACopyIsComparedWithTheListItCameFrom reads a store as another machine would that has
// these rows and the list: nothing is wrong, and a change of any of them is found by both
// ways to compare.
func TestACopyIsComparedWithTheListItCameFrom(t *testing.T) {
	t.Parallel()
	d := oneOfEach(t)
	if err := d.Tx(func(tx *db.Tx) error {
		for i, key := range []string{"candidates/b", "candidates/a"} {
			if err := tx.SettingPut(db.Setting{Key: key, Value: []byte(`{"name":"x"}`), Position: int64(10 * (i + 1)), Stamp: 9, Machine: "01THIS"}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	peer, err := db.Open(d.Dir(), db.Options{Machine: "01PEER"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	if wrong := Miscopied(t, peer); len(wrong) > 0 {
		t.Fatalf("the copy differs from its list: %v", wrong)
	}
	if wrong := Miscopied(t, d); len(wrong) > 0 {
		t.Errorf("a machine's own rows are not copies: %v", wrong)
	}
	rows := SharedRows(t, peer)
	for _, want := range []string{"key=candidates/b", "key=candidates/a"} {
		if !slices.ContainsFunc(rows, func(r string) bool { return strings.HasPrefix(r, "setting ") && strings.Contains(r, want) }) {
			t.Errorf("no %s in %v", want, rows)
		}
	}

	raw := RawOpen(t, db.SharedPath(d.Dir()))
	// Where an item is stands for its place in the list, and the number itself for nothing.
	mustExec(t, raw, `UPDATE setting SET position = position * 2 WHERE key LIKE 'candidates/%'`)
	if got := SharedRows(t, peer); !slices.Equal(got, rows) {
		t.Errorf("other numbers for the same order are told apart:\n%s", strings.Join(got, "\n"))
	}
	mustExec(t, raw, `UPDATE setting SET position = 1 WHERE key = 'candidates/a'`)
	if got := SharedRows(t, peer); slices.Equal(got, rows) {
		t.Error("another order is not told apart")
	}
	mustExec(t, raw, `UPDATE binding SET feature = 'other'`)
	if wrong := Miscopied(t, peer); !slices.ContainsFunc(wrong, func(s string) bool { return strings.Contains(s, "binding.feature") }) {
		t.Errorf("a changed row is not found: %v", wrong)
	}
}
