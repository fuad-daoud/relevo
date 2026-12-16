package store

import (
	"errors"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/sanitize"
)

// ErrWrittenElsewhere reports a binding another machine writes: this one holds a
// copy it may read, and never loads, sends or saves it.
var ErrWrittenElsewhere = errors.New("binding written by another machine")

// WrittenElsewhereError names the machine that writes a binding.
type WrittenElsewhereError struct {
	Name string
	// Writer is the installation id and Label the name it reports.
	Writer string
	Label  string
	// RecordID is the copy this machine holds.
	RecordID string
}

// Who names the writing machine: its label when it has one, otherwise its id.
func (e *WrittenElsewhereError) Who() string {
	if label := sanitize.StripControls(e.Label); label != "" {
		return label
	}
	return sanitize.StripControls(e.Writer)
}

func (e *WrittenElsewhereError) Error() string {
	return fmt.Sprintf("binding %q belongs to %s, and this machine keeps its history: use another name here",
		sanitize.StripControls(e.Name), e.Who())
}

func (e *WrittenElsewhereError) Is(target error) bool { return target == ErrWrittenElsewhere }

// writtenElsewhere is the error load returns for a name this machine created and
// another one writes, or nil when there is no such record. The record keeps its name
// here, so a fresh bind is refused in words and not by a unique index. A failed read
// is err and never nil, which load would answer as a missing binding: a chain ends on
// one of those.
func (s *Store) writtenElsewhere(d *db.DB, name string) (foreign *WrittenElsewhereError, err error) {
	rec, found, err := d.ForeignRecord(s.owner, name)
	if err != nil || !found || rec.Creator != d.Machine() {
		return nil, err
	}
	out := &WrittenElsewhereError{Name: name, Writer: rec.Writer, RecordID: rec.ID}
	if list, lerr := d.InstallationList(); lerr == nil {
		for _, in := range list {
			if in.ID == out.Writer {
				out.Label = in.Label
			}
		}
	}
	return out, nil
}

// ForeignRecord reads this machine's copy of a binding another machine writes. It
// comes back as an archived one because that is how it reads: by its record id,
// with no live overlay.
func (s *Store) ForeignRecord(recordID string) (ArchivedBinding, error) {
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
