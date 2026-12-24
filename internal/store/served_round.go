package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
)

// ErrRoundNotSettled reports a round of which something may still be written, so there
// is no telling yet what all of it is.
var ErrRoundNotSettled = errors.New("the round has not settled yet")

// SettledRound is everything the store has of one round that nothing writes any more.
type SettledRound struct {
	Binding ArchivedBinding
	Served  db.ServedRound
	// Row is nil for a round the history has no row for.
	Row    *db.Round
	Events []db.Event
	Files  []db.RoundFile
	// Old is what else the conversion kept of a round from before it, nil for any other.
	Old json.RawMessage
}

// SettledRound reads one round a server holds for a client, whether the binding is
// still live or not. A file on the disk that is not saved yet is saved first. It is
// ErrRoundNotSettled while anything may still write to the round, and ErrNotFound when
// this store holds no such round for anybody.
func (t *Tx) SettledRound(recordID string, round int) (SettledRound, error) {
	d, err := t.s.dbForWrite()
	if err != nil {
		return SettledRound{}, err
	}
	copied, err := t.s.Copy(recordID)
	if err != nil {
		return SettledRound{}, err
	}
	served, err := t.s.servedRound(d, copied, round)
	if err != nil {
		return SettledRound{}, err
	}
	if err := t.settle(d, copied, round, true); err != nil {
		return SettledRound{}, err
	}
	out := SettledRound{Binding: copied, Served: served}
	rounds, err := d.Rounds(recordID)
	if err != nil {
		return SettledRound{}, err
	}
	if i := slices.IndexFunc(rounds, func(r db.Round) bool { return r.Number == round }); i >= 0 {
		out.Row = &rounds[i]
	}
	events, err := d.Events(recordID, 0)
	if err != nil {
		return SettledRound{}, err
	}
	for _, e := range events {
		// An entry of no round belongs to the first one.
		if max(e.Round, 1) == round {
			out.Events = append(out.Events, e)
		}
	}
	files, err := d.RoundFileList(recordID)
	if err != nil {
		return SettledRound{}, err
	}
	out.Files = slices.DeleteFunc(files, func(f db.RoundFile) bool { return f.Round != round })
	if served.Needs == db.HistoryNeeds {
		if out.Old, err = d.OldFacts(recordID, round); err != nil {
			return SettledRound{}, err
		}
	}
	return out, nil
}

func (s *Store) servedRound(d *db.DB, b ArchivedBinding, round int) (db.ServedRound, error) {
	rounds, err := d.ServedRounds(b.RecordID)
	if err != nil {
		return db.ServedRound{}, err
	}
	i := slices.IndexFunc(rounds, func(r db.ServedRound) bool { return r.Number == round })
	if b.Binding.Owner != s.owner || s.owner == "" || i < 0 {
		return db.ServedRound{}, fmt.Errorf("round %d of %s: %w", round, b.RecordID, ErrNotFound)
	}
	return rounds[i], nil
}

// settle saves what is left on the disk of a round, or says that it has not settled.
// A binding that is off the live list had all of it saved when it went. With all, a
// file that cannot be opened is an error: what the round holds is then not known, and
// the caller would let somebody delete it.
func (t *Tx) settle(d *db.DB, b ArchivedBinding, round int, all bool) error {
	cur, err := t.s.live(d, b.Binding.Name)
	if err != nil || cur == nil || cur.row.ID != b.RecordID {
		return err
	}
	if round >= cur.b.Round && cur.b.State != StateDone {
		return fmt.Errorf("round %d of %q is open: %w", round, cur.b.Name, ErrRoundNotSettled)
	}
	what, err := t.stillWriting(cur.b, round)
	if err != nil {
		return err
	}
	if what != "" {
		return fmt.Errorf("round %d of %q: %s: %w", round, cur.b.Name, what, ErrRoundNotSettled)
	}
	t.stripAgain(d, cur, round)
	files, err := t.s.roundFilesOfDir(cur.b.Name, round)
	if err != nil {
		return err
	}
	rows, err := d.RoundFileList(b.RecordID)
	if err != nil {
		return err
	}
	known := make(map[string]db.RoundFile, len(rows))
	for _, row := range rows {
		known[row.Name] = row
	}
	left, err := t.s.leftToSave(cur.b.Name, files, known)
	if err != nil {
		return err
	}
	saved, err := t.putDisk(cur.b.Name, left, all)
	if err != nil {
		return err
	}
	return t.saveFiles(d, cur, saved, false)
}

// leftToSave returns the files that are not what their rows tell. One that was saved and
// is written to again is ErrRoundNotSettled until it is quiet: each save keeps the whole
// file once more, and the next write would make that one old too.
func (s *Store) leftToSave(binding string, files []diskRoundFile, rows map[string]db.RoundFile) ([]diskRoundFile, error) {
	var left []diskRoundFile
	for _, f := range files {
		info, ok, err := s.statDisk(binding, f.path)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !ok {
			continue // it went away, or is no file
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", f.name, err)
		}
		row, known := rows[f.name]
		if known && row.Bytes == info.Size() && row.MTime.Equal(info.ModTime()) {
			continue
		}
		if known && time.Since(info.ModTime()) < quietAfter {
			return nil, fmt.Errorf("round file %s was just written again: %w", f.name, ErrRoundNotSettled)
		}
		left = append(left, f)
	}
	return left, nil
}

// stillWriting names what may still write a file of b's round, "" for nothing. What has
// started is asked as well as what has left a file: a check's log is made after the
// check began.
func (t *Tx) stillWriting(b Binding, round int) (string, error) {
	if b.GateRun != nil && b.GateRun.Round == round {
		return "its acceptance check runs", nil
	}
	if b.CheckRun != nil && !b.CheckRun.Settled() && b.CheckRun.Round == round {
		return "a check runs", nil
	}
	if slices.ContainsFunc(b.Consults, func(c Consult) bool { return c.Round == round && ConsultActive(c) }) {
		return "a consult runs", nil
	}
	if round == b.Round && b.Builder.PID != 0 {
		return "its runner has not been seen to end", nil
	}
	if !t.s.StreamDrained(b, round) && !t.s.streamLeft(b, round) {
		return "its output is still read", nil
	}
	open, err := t.ChainCheckOpen()
	if err != nil {
		return "", err
	}
	prefix := fmt.Sprintf("%03d-", round)
	for _, c := range open {
		if member, name, ok := t.s.bindingRelOf(c.Log); ok && member == b.Name && strings.HasPrefix(name, prefix) {
			return "its chain's check runs", nil
		}
	}
	return "", nil
}

// streamLeft reports whether the runner of round is gone and left a stream that does not
// say so: one that was killed with its supervisor writes no end, and its output is all
// there will be.
func (s *Store) streamLeft(b Binding, round int) bool {
	info, err := os.Stat(s.StreamPath(b.Name, round))
	return err == nil && b.Builder.PID == 0 && time.Since(info.ModTime()) >= staleStreamAfter
}

// ConfirmRound records that the round is held elsewhere as manifest names it, so that it
// may be deleted here.
func (t *Tx) ConfirmRound(recordID string, round int, manifest string, at time.Time) error {
	d, err := t.s.dbForWrite()
	if err != nil {
		return err
	}
	return d.Tx(func(tx *db.Tx) error { return tx.ServedConfirm(recordID, round, manifest, at) })
}

// UnconfirmRound makes the server wait for the round again.
func (t *Tx) UnconfirmRound(recordID string, round int) error {
	d, err := t.s.dbForWrite()
	if err != nil {
		return err
	}
	return d.Tx(func(tx *db.Tx) error { return tx.ServedUnconfirm(recordID, round) })
}

// ServedRounds returns the rounds this store holds of one binding for its client.
func (s *Store) ServedRounds(recordID string) ([]db.ServedRound, error) {
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return nil, err
	}
	return d.ServedRounds(recordID)
}

// WaitingRounds returns the rounds this store's client has not confirmed, the oldest
// first.
func (s *Store) WaitingRounds() ([]db.WaitingRound, error) {
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return nil, err
	}
	return d.WaitingRounds(s.owner)
}

// RemovedServed returns the bindings of this store's client that left the live list and
// were not purged.
func (s *Store) RemovedServed() ([]ArchivedBinding, error) {
	return s.archivedRows(func(d *db.DB) ([]db.Binding, error) { return d.RemovedServed(s.owner) })
}

func (s *Store) archivedRows(query func(*db.DB) ([]db.Binding, error)) ([]ArchivedBinding, error) {
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return nil, err
	}
	rows, err := query(d)
	if err != nil {
		return nil, err
	}
	out := make([]ArchivedBinding, 0, len(rows))
	for _, row := range rows {
		b, err := archivedOf(row)
		if err != nil {
			return nil, err
		}
		b.ArchivedAt = *row.RemovedAt
		out = append(out, b)
	}
	return out, nil
}

// Purge deletes a removed binding that a server held, with its rounds, entries and
// names of files. It is db.ErrNotPurgeable while any round of it is not confirmed.
func (t *Tx) Purge(recordID string) error {
	d, err := t.s.dbForWrite()
	if err != nil {
		return err
	}
	return d.Tx(func(tx *db.Tx) error { return tx.BindingPurge(recordID) })
}

// OpenSaved opens the saved file with these contents. It reads the file to its end
// first and hands out none of a damaged one.
func (s *Store) OpenSaved(hash string) (io.ReadCloser, error) {
	d, err := s.dbForRead()
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, fmt.Errorf("%w: %s", filestore.ErrMissing, hash)
	}
	return filestore.At(db.FilesDir(d.Dir())).Open(hash)
}
