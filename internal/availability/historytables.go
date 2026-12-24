package availability

import (
	"strings"

	"github.com/fuad-daoud/relevo/internal/db"
)

// The row half of the two histories: each observation is one row, with the id of the
// machine that made it, a fresh ULID and its time as Unix milliseconds. The rows are
// append-only: nothing updates or deletes one.

// ownerMark stands between a row's ULID and the client of a server whose round it is
// about: two clients can give their bindings one name, and the binding is all else that a
// row says of it.
const ownerMark = "~"

func eventID(owner string) string {
	if owner == "" {
		return db.NewID()
	}
	return db.NewID() + ownerMark + owner
}

func ownerOfEvent(id string) string {
	_, owner, _ := strings.Cut(id, ownerMark)
	return owner
}

// eventRow is one observation as the row the limits' history keeps.
func eventRow(ev Event) db.LimitEvent {
	row := db.LimitEvent{
		ID:       eventID(ev.Owner),
		AtMS:     db.UnixMS(ev.At),
		Kind:     string(ev.Kind),
		Provider: ev.Provider,
		Account:  ev.Account,
		Token:    ev.Token,
		Source:   ev.Source,
		Binding:  ev.Binding,
		Note:     ev.Note,
	}
	if !ev.Since.IsZero() {
		since := db.UnixMS(ev.Since)
		row.SinceMS = &since
	}
	return row
}

// recordSample commits one probe result as one row of latency_sample. A failure is
// returned and not fatal to the probe: one that measured a candidate must not be
// reported as broken because its history could not be written.
func recordSample(d Deps, s Sample) error {
	if d.History == nil {
		return nil
	}
	return d.History.InsertLatencySample(d.History.Machine(), db.LatencySample{
		ID:      db.NewID(),
		AtMS:    db.UnixMS(s.At),
		Token:   s.Token,
		Host:    s.Host,
		TTFTMS:  s.TTFTMS,
		TotalMS: s.TotalMS,
		Err:     s.Err,
	})
}
