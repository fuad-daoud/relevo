package store

import (
	"errors"
	"testing"
)

func TestNewNameRefusesRelevosOwnPlaces(t *testing.T) {
	t.Parallel()

	for _, name := range ownNames {
		if err := NewName(name); !errors.Is(err, ErrInvalidName) {
			t.Errorf("NewName(%q) = %v, want ErrInvalidName: removing that binding removes relevo's own data", name, err)
		}
		if err := ValidName(name); err != nil {
			t.Errorf("ValidName(%q) = %v, want nil: a binding that has the name must stay readable", name, err)
		}
	}
	for _, name := range []string{"server", "tmp2", "stores", "shop.1"} {
		if err := NewName(name); err != nil {
			t.Errorf("NewName(%q) = %v, want nil", name, err)
		}
	}
	if err := NewName("Plb"); !errors.Is(err, ErrInvalidName) {
		t.Errorf("NewName(Plb) = %v, want ValidName's refusal", err)
	}
}
