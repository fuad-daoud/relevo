package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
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
	inst, err := installation.Load(root)
	if err != nil {
		return nil, db.NotWritable(err)
	}
	return db.Open(dir, db.Options{Machine: inst.ID, Label: inst.Label, Busy: busy})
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

// recordEventOf projects a LogEntry onto the binding_event columns.
func recordEventOf(e LogEntry, entryJSON string) db.RecordEvent {
	return db.RecordEvent{
		Seq:         e.Seq,
		TS:          e.TS,
		Round:       e.Round,
		Direction:   string(e.Direction),
		Kind:        string(e.Kind),
		Confirmed:   e.Confirmed,
		DeliveredAt: e.DeliveredAt,
		Route:       e.Route,
		JSON:        entryJSON,
	}
}

// logEntriesOf decodes stored events back into LogEntry values. entry_json is
// authoritative for the content; Seq, Confirmed, DeliveredAt and Route come
// from the promoted columns.
func logEntriesOf(events []db.RecordEvent) ([]LogEntry, error) {
	if len(events) == 0 {
		return nil, nil
	}
	out := make([]LogEntry, 0, len(events))
	for _, ev := range events {
		var e LogEntry
		if err := json.Unmarshal([]byte(ev.JSON), &e); err != nil {
			return nil, fmt.Errorf("decode log entry: %w", err)
		}
		e.Seq = ev.Seq
		e.Confirmed = ev.Confirmed
		e.DeliveredAt = ev.DeliveredAt
		e.Route = ev.Route
		out = append(out, e)
	}
	return out, nil
}
