package relevo

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/usage"
)

// TestStatusRowCarriesTheDetailFigures: a status row of a running headless
// round carries the live diff, the live usage and the builder log's tail.
func TestStatusRowCarriesTheDetailFigures(t *testing.T) {
	t.Parallel()

	fr := newFakeRunner()
	rt, b := sentHeadless(t, fr)
	fg := &fakeGit{worktreeStat: git.Stat{FilesChanged: 3, Insertions: 7, Deletions: 2}}
	fu := &fakeUsage{peekSamples: []usage.Sample{{Tokens: usage.Tokens{In: 11, Out: 5}}}}
	rt.Git, rt.Usage = fg, fu

	// liveStat caches by name and baseline tree for the life of the process, so
	// the baseline is this test's own.
	b.RoundBaselineTree = "baseline-detail-" + runSuffix()
	b.CWD = "/repo"
	if err := rt.Store.Save(b); err != nil {
		t.Fatalf("save binding: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(b.Builder.LogPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.Builder.LogPath, []byte("l1\nl2\nl3\nl4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := Status(context.Background(), rt)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(rep.Bindings) != 1 {
		t.Fatalf("bindings = %d, want 1", len(rep.Bindings))
	}
	row := rep.Bindings[0]
	if row.Live == nil || row.LiveUsage == nil || row.Headless == nil {
		t.Fatalf("Live %+v LiveUsage %+v Headless %+v, want all three", row.Live, row.LiveUsage, row.Headless)
	}
	if want := []string{"l2", "l3", "l4"}; !reflect.DeepEqual(row.Headless.Tail, want) {
		t.Errorf("Tail = %q, want %q", row.Headless.Tail, want)
	}
}
