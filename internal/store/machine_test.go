package store

import (
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
)

// TestSavedRecordCarriesTheInstallationID pins that the store opens the
// database as the machine the installation file beside it names, so
// a saved record is scoped to this installation and to nothing else.
func TestSavedRecordCarriesTheInstallationID(t *testing.T) {
	root := t.TempDir()
	s := storeAt(t, root)

	inst, err := installation.Load(root)
	if err != nil {
		t.Fatalf("installation.Load: %v", err)
	}
	if err := s.Save(newBinding("api", "/repo")); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// The store's own handle reads the record back.
	d, err := s.DB()
	if err != nil {
		t.Fatalf("DB: %v", err)
	}
	if _, ok, err := d.LiveBinding("", "api"); err != nil || !ok {
		t.Fatalf("store LiveBinding = (_, %v, %v), want the saved row", ok, err)
	}

	// A handle opened with this installation's id sees it too, and a handle
	// opened with any other id sees nothing: the stored machine is the id the
	// installation file holds, not an empty default.
	own, err := db.Open(s.StoresDir(), db.Options{Machine: inst.ID})
	if err != nil {
		t.Fatalf("Open own machine: %v", err)
	}
	t.Cleanup(func() { _ = own.Close() })
	if _, ok, err := own.LiveBinding("", "api"); err != nil || !ok {
		t.Errorf("own-machine LiveBinding = (_, %v, %v), want the saved row", ok, err)
	}

	other, err := db.Open(s.StoresDir(), db.Options{Machine: "01OTHERINSTALLATION0000000"})
	if err != nil {
		t.Fatalf("Open other machine: %v", err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if _, ok, err := other.LiveBinding("", "api"); err != nil || ok {
		t.Errorf("other-machine LiveBinding = (_, %v, %v), want no row", ok, err)
	}
	if list, err := other.LiveBindings(""); err != nil {
		t.Fatalf("other-machine LiveBindings: %v", err)
	} else if len(list) != 0 {
		t.Errorf("other-machine LiveBindings = %+v, want no rows", list)
	}
}
