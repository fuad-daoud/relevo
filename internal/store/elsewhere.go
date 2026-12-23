package store

import (
	"errors"
	"fmt"
	"strings"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/sanitize"
)

// ErrOtherMachine reports a binding another machine writes: this one may have a
// copy of it, which it reads, and never sends to, saves or ends it.
var ErrOtherMachine = errors.New("binding of another machine")

// ErrNotHereYet reports a file of another machine's round whose contents did not come here.
// It is neither damaged nor lost: the machine that wrote it has it.
var ErrNotHereYet = errors.New("the contents are not here yet, and only the machine that wrote them may have them")

// OtherMachineError names the machine that writes a binding.
type OtherMachineError struct {
	// Name is the binding's own, and Asked how it was asked for: machine/name.
	Name, Asked string
	// Machine is the id of the machine that writes it.
	Machine string
	// RecordID is the copy this machine holds.
	RecordID string
}

// Who names the machine as the one who asked did: by its label, or by its id.
func (e *OtherMachineError) Who() string {
	who, _, _ := cutMachine(e.Asked)
	return sanitize.StripControls(who)
}

func (e *OtherMachineError) Error() string {
	return fmt.Sprintf("binding %q belongs to %s, and this machine only reads it",
		sanitize.StripControls(e.Name), e.Who())
}

func (e *OtherMachineError) Is(target error) bool { return target == ErrOtherMachine }

// cutMachine splits a binding's name that says whose it is. A label may hold a slash
// and a binding's name does not.
func cutMachine(asked string) (machine, name string, ok bool) {
	i := strings.LastIndexByte(asked, '/')
	if i < 0 {
		return "", asked, false
	}
	return asked[:i], asked[i+1:], true
}

// ownName refuses a name that cannot be one of this machine's bindings. It is asked
// before the name becomes a path or a row. machine/name is a binding of another
// machine when this one has a copy of it, and no name otherwise.
func (s *Store) ownName(name string) error {
	invalid := ValidName(name)
	machine, bare, ok := cutMachine(name)
	if invalid == nil || !ok {
		return invalid
	}
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return errors.Join(invalid, err)
	}
	row, found, err := d.OtherMachinesBinding(machine, bare)
	if err != nil || !found {
		return errors.Join(invalid, err)
	}
	return &OtherMachineError{Name: row.Name, Asked: name, Machine: row.Machine, RecordID: row.ID}
}

// Copy reads a binding by its id, whoever writes it and whether it is live or not. It
// comes without its live fields, which only the machine that writes it has.
func (s *Store) Copy(recordID string) (ArchivedBinding, error) {
	d, err := s.dbForRead()
	if err != nil {
		return ArchivedBinding{}, err
	}
	var row db.Binding
	found := false
	if d != nil {
		if row, found, err = d.BindingByID(recordID); err != nil {
			return ArchivedBinding{}, err
		}
	}
	if !found {
		return ArchivedBinding{}, fmt.Errorf("binding %s: %w", recordID, ErrNotFound)
	}
	return archivedOf(row)
}
