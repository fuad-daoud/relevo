package convert

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
)

// clock is when every conversion of these tests runs.
func clock() time.Time { return oldfixture.Start.AddDate(0, 1, 0) }

// convertTo converts the old files in root into a folder beside them.
// Each of harm is done to it between the build and the comparison.
func convertTo(t testing.TB, root string, step func(string) error, harm ...func(testing.TB, string)) (string, *Report, error) {
	t.Helper()
	dir := filepath.Join(root, ".stores.building-test")
	if step == nil {
		step = func(string) error { return nil }
	}
	if len(harm) > 0 {
		then := step
		step = func(name string) error {
			if name == StepBuilt {
				for _, do := range harm {
					do(t, dir)
				}
			}
			return then(name)
		}
	}
	rep, err := Into(context.Background(), Options{Root: root, Now: clock, Step: step}, dir)
	return dir, rep, err
}

// mustConvert fails the test for an error and for every difference.
func mustConvert(t testing.TB, root string) (string, *Report) {
	t.Helper()
	dir, rep, err := convertTo(t, root, nil)
	for _, d := range rep.Differences {
		t.Errorf("difference: %s", d)
	}
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	return dir, rep
}

// released is a copy of the pair v0.27.3 wrote.
func released(t testing.TB) string {
	t.Helper()
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(filepath.Join("testdata", "old-v0.27.3"))); err != nil {
		t.Fatal(err)
	}
	return root
}

func fixture(t testing.TB, s oldfixture.Spec) string {
	t.Helper()
	root := t.TempDir()
	oldfixture.Build(t, root, s)
	return root
}

func TestConvertTheReleasedPair(t *testing.T) {
	mustConvert(t, released(t))
}

func TestConvertZen(t *testing.T) {
	mustConvert(t, fixture(t, oldfixture.Zen(t)))
}
