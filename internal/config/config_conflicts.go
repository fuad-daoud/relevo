package config

import (
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
)

// Conflict is an edit of one item that lost to one its author did not know of, as it is
// told to the owner.
type Conflict struct {
	Key        string
	Kept, Lost Edit
	// Rev is the revision that keeps the edit that lost, which Restore brings back.
	Rev int64

	row db.Conflict
}

// Edit names an edit by who made it and when.
type Edit struct {
	Machine string
	At      time.Time
}

// Conflicts returns the conflicts that the owner has not seen yet, oldest first. Looking
// marks nothing: only ConflictsSeen does. An error can come with those that can be read.
func (s *Store) Conflicts() ([]Conflict, error) {
	rows, broken := s.db.Conflicts()
	if len(rows) == 0 {
		return nil, broken
	}
	names, err := s.db.MachineNames()
	if err != nil {
		return nil, err
	}
	edit := func(e entry.Edit) Edit {
		name := names[e.Machine]
		if name == "" {
			name = e.Machine
		}
		return Edit{Machine: name, At: e.Stamp.Time().UTC()}
	}
	out := make([]Conflict, len(rows))
	for i, row := range rows {
		out[i] = Conflict{Key: row.Key, Kept: edit(row.Kept), Lost: edit(row.Lost), Rev: row.LostRev, row: row}
	}
	return out, broken
}

// ConflictsSeen notes that the owner was told of these. One that came since they were read
// stays to be told.
func (s *Store) ConflictsSeen(shown []Conflict) error {
	if len(shown) == 0 {
		return nil
	}
	rows := make([]db.Conflict, len(shown))
	for i, c := range shown {
		rows[i] = c.row
	}
	return s.db.ConflictsSeen(rows, s.now())
}
