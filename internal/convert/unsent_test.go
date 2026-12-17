package convert

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
)

func TestUnsent(t *testing.T) {
	marker := func(on string) oldfixture.Row {
		return row("kv", fieldz{"key": syncOnKey, "value_json": on, "updated_at": later(0)})
	}
	repo := row("repo", fieldz{"id": "r", "origin_url": gitURL, "first_seen": later(0)})
	pending := row("shared_pending", fieldz{"origin": oldfixture.Other, "seq": 1, "entry": "{}", "parked_at": later(0)})
	for name, tc := range map[string]struct {
		rows []oldfixture.Row
		want func(int) bool
	}{
		"never on":             {[]oldfixture.Row{repo}, func(n int) bool { return n == 0 }},
		"turned off":           {[]oldfixture.Row{repo, marker("false")}, func(n int) bool { return n == 0 }},
		"on":                   {[]oldfixture.Row{repo, marker("true")}, func(n int) bool { return n > 0 }},
		"an edit not taken in": {[]oldfixture.Row{pending}, func(n int) bool { return n == 1 }},
	} {
		n, err := Unsent(context.Background(), fixture(t, oldfixture.Spec{Shared: tc.rows, KeepOutbox: true}))
		if err != nil || !tc.want(n) {
			t.Errorf("%s: %d, %v", name, n, err)
		}
	}
	if _, err := Unsent(context.Background(), filepath.Join(t.TempDir(), "none")); err == nil {
		t.Error("a folder that is not there has nothing unsent")
	}
}
