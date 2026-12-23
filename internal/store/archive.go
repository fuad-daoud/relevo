package store

import (
	"errors"
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
)

// ArchivedBinding is one binding that is not live here: what it was, and the id its
// events and files hang off. ArchivedAt is zero for one that was only unbound.
type ArchivedBinding struct {
	Binding    Binding
	RecordID   string
	ArchivedAt time.Time
}

func archivedOf(row db.Binding) (ArchivedBinding, error) {
	st, err := decodeRow(row)
	if err != nil {
		return ArchivedBinding{}, err
	}
	out := ArchivedBinding{Binding: st.b, RecordID: row.ID}
	if st.b.Archived && row.RemovedAt != nil {
		out.ArchivedAt = *row.RemovedAt
	}
	return out, nil
}

// SealAll seals every round present among name's NNN-* files, ignoring
// Sealable: the caller has already stopped the builder. It fails on a file that cannot
// be opened, because the caller removes the directory next.
func (t *Tx) SealAll(name string) (int, error) {
	rounds, err := t.s.RoundsOnDisk(name)
	if err != nil {
		return 0, err
	}

	total := 0
	for _, r := range rounds {
		files, err := t.s.roundFilesOfDir(name, r)
		if err != nil {
			return total, err
		}
		n, err := t.sealFiles(name, r, files, true)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// Removed returns the newest binding of this name that was taken off the live list,
// archived or not, and whether there is one.
func (s *Store) Removed(name string) (ArchivedBinding, bool, error) {
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return ArchivedBinding{}, false, err
	}
	row, ok, err := d.RemovedBinding(s.owner, name)
	if err != nil || !ok {
		return ArchivedBinding{}, false, err
	}
	out, err := archivedOf(row)
	return out, err == nil, err
}

// HasArchived reports whether name was used by an archived chain or binding:
// a live name is free, so a create must ask the record layer rather than
// reaching into the database around the store.
func (s *Store) HasArchived(name string) (bool, error) {
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return false, err
	}
	return d.HasArchived(s.owner, name)
}

// RecordID returns name's live record id, the id a caller names a binding by
// when it holds only the binding's name -- a served binding's view reports it,
// and the link columns point at it. A binding that does not exist is
// ErrNotFound.
func (s *Store) RecordID(name string) (string, error) {
	d, err := s.dbForRead()
	if err != nil {
		return "", err
	}
	if d == nil {
		return "", fmt.Errorf("%s: %w", name, ErrNotFound)
	}
	id, err := s.liveID(d, name)
	if err == nil && id == "" {
		err = fmt.Errorf("%s: %w", name, ErrNotFound)
	}
	return id, err
}

// ArchivedLog returns the log of the binding recordID.
func (s *Store) ArchivedLog(recordID string) ([]LogEntry, error) {
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return nil, err
	}
	events, err := d.Events(recordID, 0)
	if err != nil {
		return nil, fmt.Errorf("read archived log %s: %w", recordID, err)
	}
	return logEntriesOf(events)
}

// ArchivedFile returns the sealed bytes of one of recordID's round files.
func (s *Store) ArchivedFile(recordID, name string) ([]byte, bool, error) {
	d, err := s.dbForRead()
	if err != nil {
		return nil, false, err
	}
	if d == nil {
		return nil, false, nil
	}
	row, ok, err := d.RoundFileGet(recordID, name)
	if err != nil || !ok {
		return nil, false, err
	}
	body, err := savedContents(d, row)
	if errors.Is(err, filestore.ErrMissing) {
		// A row of this machine's own that names no file is a fault, and says so.
		if b, found, rerr := d.BindingByID(recordID); rerr == nil && found && b.Machine != d.Machine() {
			err = fmt.Errorf("%s: %w", name, ErrNotHereYet)
		}
	}
	return body, err == nil, err
}

// ArchivedFiles returns the basenames of recordID's sealed round files.
func (s *Store) ArchivedFiles(recordID string) ([]string, error) {
	rows, err := s.SavedFiles(recordID)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(rows))
	for _, f := range rows {
		names = append(names, f.Name)
	}
	return names, nil
}

// SavedFiles returns the rows of recordID's sealed round files, without contents.
func (s *Store) SavedFiles(recordID string) ([]db.RoundFile, error) {
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return nil, err
	}
	return d.RoundFileList(recordID)
}
