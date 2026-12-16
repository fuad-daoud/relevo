package store

import (
	"errors"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/sanitize"
)

// ErrHandedOver reports a binding another machine writes: this one holds a copy
// it may read and no longer loads, sends or saves.
var ErrHandedOver = errors.New("binding handed over")

// HandedOverError names where a binding went.
type HandedOverError struct {
	Name string
	// To is the installation id and Label the name it reports.
	To    string
	Label string
	// Kind is how the binding left, or "" once its left mark was forgotten.
	Kind string
	// RecordID is the copy this machine still holds, or "" when it holds none.
	RecordID string
}

func (e *HandedOverError) Error() string {
	name, who := sanitize.StripControls(e.Name), e.Who()
	switch e.Kind {
	case db.LeftHandover:
		return fmt.Sprintf("binding %q is handed over to %s; relevo unbind %s takes it off this machine's list", name, who, name)
	case db.LeftTakeover:
		return fmt.Sprintf("binding %q was taken over by %s; relevo unbind %s takes it off this machine's list", name, who, name)
	}
	return fmt.Sprintf("binding %q belongs to %s, and this machine keeps its history: use another name here", name, who)
}

// Who names the machine that writes the binding: its label, else its id.
func (e *HandedOverError) Who() string {
	if who := sanitize.StripControls(e.Label); who != "" {
		return who
	}
	return sanitize.StripControls(e.To)
}

func (e *HandedOverError) Is(target error) bool { return target == ErrHandedOver }

// handedOver is the error load returns for a name with no live record of this
// machine's: the binding exists, on another machine. A record this machine
// created keeps its name here even after its left mark is gone, so it is still
// reported, and a fresh bind is refused in words and not by a unique index.
func (s *Store) handedOver(d *db.DB, name string) error {
	left, isLeft, err := d.BindingLeftByName(s.owner, name)
	if err != nil {
		return nil
	}
	roots, creator, writer, found, err := d.ForeignRoots(s.owner, name)
	if err != nil {
		return nil
	}
	out := &HandedOverError{Name: name, To: left.ToWriter, Kind: left.Kind, RecordID: roots.RecordID}
	if !isLeft {
		if !found || creator != d.Origin() {
			return nil
		}
		out.To = writer
	}
	if list, lerr := d.InstallationList(); lerr == nil {
		for _, in := range list {
			if in.ID == out.To {
				out.Label = in.Label
			}
		}
	}
	return out
}

// LeftRecord reads this machine's copy of a binding another machine writes. It
// comes back as an archived one because that is how it reads: by its record id,
// with no live overlay.
func (s *Store) LeftRecord(recordID string) (ArchivedBinding, error) {
	d, err := s.dbForRead()
	if err != nil {
		return ArchivedBinding{}, err
	}
	if d == nil {
		return ArchivedBinding{}, fmt.Errorf("record %s: %w", recordID, ErrNotFound)
	}
	rec, ok, err := d.RecordGetByID(recordID)
	if err != nil {
		return ArchivedBinding{}, err
	}
	if !ok {
		return ArchivedBinding{}, fmt.Errorf("record %s: %w", recordID, ErrNotFound)
	}
	b, err := decodeBinding([]byte(rec.JSON), rec.Name)
	if err != nil {
		return ArchivedBinding{}, err
	}
	return ArchivedBinding{Binding: b, RecordID: rec.ID}, nil
}

// Left lists every binding this machine gave away.
func (s *Store) Left() ([]db.BindingLeft, error) {
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return nil, err
	}
	return d.BindingsLeft()
}

// ForgetLeft drops the mark that name left this machine, so it is listed here no
// more. The record and its history stay as they are: another machine writes them.
func (s *Store) ForgetLeft(name string) error {
	d, err := s.dbForWrite()
	if err != nil {
		return err
	}
	// A binding leaves with two roots, its record and its history mirror, and
	// either mark alone still reads as handed over.
	for {
		left, found, err := d.BindingLeftByName(s.owner, name)
		if err != nil || !found {
			return err
		}
		if err := d.Tx(func(t *db.Tx) error { return t.ClearBindingLeft(left.RootID) }); err != nil {
			return err
		}
	}
}
