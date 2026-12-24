package doctor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/convert"
	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/store"
)

// TestDoctorSaysThatAnOlderVersionRan has somebody work with v0.27.3 after the conversion.
func TestDoctorSaysThatAnOlderVersionRan(t *testing.T) {
	root := t.TempDir()
	oldfixture.Build(t, root, oldfixture.Spec{})
	if _, err := convert.Run(context.Background(), convert.Options{Root: root}); err != nil {
		t.Fatal(err)
	}
	if c := databaseCheck(store.New(root)); c.Severity != SevOK || c.Fix != "" {
		t.Errorf("after a conversion: %+v", c)
	}
	if err := os.WriteFile(filepath.Join(root, "relevo.db-wal"), []byte("more"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := databaseCheck(store.New(root))
	if c.Severity != SevWarn || !strings.Contains(c.Detail, "relevo.db-wal was written") || !strings.Contains(c.Fix, "relevo convert --set-aside") {
		t.Errorf("after an older version ran: %+v", c)
	}
	if got := oldChangeText("", errors.New("broken")); !strings.Contains(got, "broken") {
		t.Error(got)
	}
}
