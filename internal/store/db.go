package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/flock"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/tmpdir"
)

// dbForWrite returns the store's database handle, making the stores on first
// use: the path every write takes. Path helpers, WithLock alone and
// DaemonRunning never call it, so a lock-only or path-only store opens no
// database.
func (s *Store) dbForWrite() (*db.DB, error) {
	if s.shared != nil {
		return s.shared, nil
	}
	s.dbOnce.Do(func() {
		if s.dbh, s.dbErr = OpenStores(s.root, 0); s.dbErr != nil {
			s.dbErr = fmt.Errorf("open store db %s: %w", s.StoresDir(), s.dbErr)
		}
	})
	return s.dbh, s.dbErr
}

// inUseLimit is how long an open waits while the stores are replaced.
const inUseLimit = time.Minute

// InUseLock is the file that whoever has the stores under root open to write shares a lock
// on until it closes them. Who holds it alone can put other stores in their place: no
// process goes on in the old ones, and none opens the new ones as the old machine.
func InUseLock(root string) string { return db.StoresDir(root) + ".in-use" }

// OpenStores opens the stores under root for the machine the installation file
// beside them names, making root, the file and the stores when they are absent.
// busy bounds each wait for a turn to write; zero keeps the defaults.
func OpenStores(root string, busy time.Duration) (*db.DB, error) {
	dir := db.StoresDir(root)
	// Before the two lines below, which would leave something in a root that has
	// yet to be converted.
	if err := db.CheckConverted(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, tmpdir.StateRootMode); err != nil {
		return nil, fmt.Errorf("create %s: %w", root, db.NotWritable(err))
	}
	release, err := flock.AcquireShared(context.Background(), InUseLock(root), cmp.Or(busy, inUseLimit))
	if errors.Is(err, flock.ErrTimeout) {
		return nil, fmt.Errorf("relevo machine renew replaces the stores: %w: %w", db.ErrBusy, err)
	}
	if err != nil {
		return nil, db.NotWritable(err)
	}
	inst, err := installation.Load(root)
	if err != nil {
		release()
		return nil, db.NotWritable(err)
	}
	d, err := db.Open(dir, db.Options{Machine: inst.ID, Label: inst.Label, Busy: busy, Closed: release})
	if err != nil {
		release()
	}
	return d, err
}

// dbForRead returns the store's database handle without creating the database:
// (nil, nil) when the root has no stores, which every read path treats as "no
// rows". Only a write creates them. A root that still holds an older relevo's
// data is an error and not "no rows": the rows are there.
func (s *Store) dbForRead() (*db.DB, error) {
	if s.shared != nil {
		return s.shared, nil
	}
	dir := s.StoresDir()
	if _, err := os.Stat(db.SharedPath(dir)); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("open store db %s: %w", dir, err)
		}
		if err := db.CheckConverted(dir); err != nil {
			return nil, fmt.Errorf("open store db %s: %w", dir, err)
		}
		return nil, nil
	}
	return s.dbForWrite()
}

// DB is the exported form of dbForWrite, making the stores on first use.
func (s *Store) DB() (*db.DB, error) { return s.dbForWrite() }

// DBIfExists is the exported form of dbForRead.
func (s *Store) DBIfExists() (*db.DB, error) { return s.dbForRead() }

// ErrClosed is what a store closed before its first write returns from that
// write.
var ErrClosed = errors.New("store closed")

// Close closes the database this store opened, if it opened one; a shared
// store's handle belongs to its caller and is left open. A store that never
// opened its database is marked closed without opening it, so a later write
// cannot open a handle nobody will close. Close is idempotent.
func (s *Store) Close() error {
	if s.shared != nil {
		return nil
	}
	s.dbOnce.Do(func() { s.dbErr = ErrClosed })
	var err error
	s.closeOnce.Do(func() {
		if s.dbh != nil {
			err = s.dbh.Close()
		}
	})
	return err
}

// eventOf is e's row: what the entry says as JSON, and beside it, in columns, where its
// file is and whether it was delivered. Those are about this machine and change after
// the entry was written, which never does.
func eventOf(e LogEntry) (db.Event, error) {
	said := e
	said.Path, said.Confirmed, said.DeliveredAt, said.Route, said.AdmittedAt = "", false, nil, "", nil
	raw, err := json.Marshal(storedEntry{logEntryAlias: (*logEntryAlias)(&said)})
	if err != nil {
		return db.Event{}, fmt.Errorf("encode log entry: %w", err)
	}
	return db.Event{
		Seq: e.Seq, TS: e.TS, Round: e.Round, Kind: string(e.Kind), Direction: string(e.Direction), Entry: string(raw),
		Path: e.Path, Confirmed: e.Confirmed, DeliveredAt: e.DeliveredAt, Route: e.Route, AdmittedAt: e.AdmittedAt,
	}, nil
}

// storedEntry is a log entry without the one key that is written even when it is zero
// and that a column holds.
type storedEntry struct {
	*logEntryAlias
	Confirmed omitted `json:"confirmed,omitempty"`
}

// EntryOf is the log entry an event's row holds.
func EntryOf(ev db.Event) (LogEntry, error) {
	var e LogEntry
	if err := json.Unmarshal([]byte(ev.Entry), &e); err != nil {
		return LogEntry{}, fmt.Errorf("decode log entry: %w", err)
	}
	e.Seq = ev.Seq
	e.Path, e.Confirmed, e.DeliveredAt, e.Route, e.AdmittedAt = ev.Path, ev.Confirmed, ev.DeliveredAt, ev.Route, ev.AdmittedAt
	return e, nil
}

func logEntriesOf(events []db.Event) ([]LogEntry, error) {
	if len(events) == 0 {
		return nil, nil
	}
	out := make([]LogEntry, 0, len(events))
	for _, ev := range events {
		e, err := EntryOf(ev)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// ArrivedEvent is the row of a log entry that another machine wrote, whose text is kept as
// it came. It was delivered there, and nothing here may take it for one that is still owed.
func ArrivedEvent(round, seq int, text string) (db.Event, error) {
	ev := db.Event{Seq: seq, Round: round, Entry: text, Confirmed: true}
	e, err := EntryOf(ev)
	if err != nil {
		return db.Event{}, err
	}
	ev.TS, ev.Kind, ev.Direction = e.TS, string(e.Kind), string(e.Direction)
	return ev, nil
}
