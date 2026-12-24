package store

import (
	"fmt"
	"log/slog"

	"github.com/fuad-daoud/relevo/internal/db"
)

// stored is one binding as the database has it.
type stored struct {
	row db.Binding
	b   Binding
	// version is the version of the live document that goes with the row, live what that
	// document holds, and lost whether it could not be found.
	version uint64
	live    liveOverlay
	lost    bool
}

// decodeRow decodes a row, without the live fields, which are in another file.
func decodeRow(row db.Binding) (stored, error) {
	b, version, err := joinWith([]byte(row.Doc), []byte(row.LocalDoc))
	if err != nil {
		return stored{}, fmt.Errorf("decode binding %q: %w", row.Name, err)
	}
	// A binding written by a newer relevo is read-only for this binary: its
	// rewrite would erase every field this relevo does not know.
	if b.Format > BindingFormat {
		return stored{}, &ErrNewerFormat{Kind: "binding", Name: row.Name, Have: b.Format, Know: BindingFormat}
	}
	// "held" was a delivery in flight and "orphaned" meant the mastermind's
	// session had gone; both are simply active again now.
	switch b.State {
	case "held", "orphaned":
		slog.Debug("legacy binding state mapped to active", "binding", row.Name, "state", string(b.State))
		b.State = StateActive
	}
	if b.Serve != nil {
		b.Serve.ClosedRound, b.Serve.ConfirmedRound = row.ServedClosed, row.ServedConfirmed
	}
	return stored{row: row, b: b, version: version}, nil
}

// withLive puts the live fields of doc into the binding, and reports whether doc is of
// the version that goes with the row.
func (st stored) withLive(doc string) (stored, bool) {
	ov, ok := liveAt(doc, st.version, st.row.Name)
	st.live, st.lost = ov, !ok
	st.b = mergeLive(st.b, ov)
	return st, ok
}

// rereads is how often a reader asks again when a row and a live document belong to
// different saves. A save writes the two files one after the other and the older live
// document stays readable meanwhile, so a second answer fits unless another save came
// in again. A document that never fits was lost, and its fields with it.
const rereads = 3

// live returns the live binding of this name, nil when there is none.
func (s *Store) live(d *db.DB, name string) (*stored, error) {
	return liveFrom(d, name, func() (db.Binding, bool, error) { return d.LiveBinding(s.owner, name) })
}

// liveFrom is live for the row that query returns, which it asks again when the live
// document is of another save.
func liveFrom(d *db.DB, name string, query func() (db.Binding, bool, error)) (*stored, error) {
	for try := 0; ; try++ {
		row, ok, err := query()
		if err != nil {
			return nil, fmt.Errorf("read binding %q: %w", name, err)
		}
		if !ok {
			return nil, nil
		}
		st, err := decodeRow(row)
		if err != nil {
			return nil, err
		}
		doc, err := d.LiveGet(row.ID)
		if err != nil {
			return nil, err
		}
		if st, ok = st.withLive(doc); ok || try == rereads {
			return &st, nil
		}
	}
}

// liveID returns the id of the live binding of this name, "" when there is none. It is
// for a caller that needs nothing of the binding itself.
func (s *Store) liveID(d *db.DB, name string) (string, error) {
	row, ok, err := d.LiveBinding(s.owner, name)
	if err != nil {
		return "", fmt.Errorf("read binding %q: %w", name, err)
	}
	if !ok {
		return "", nil
	}
	return row.ID, nil
}

// listLive decodes the bindings that query returns. The live documents come in one
// statement, so a listing costs the same two reads whatever the number of rows.
func (s *Store) listLive(query func(*db.DB) ([]db.Binding, error)) ([]Binding, error) {
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return nil, err
	}
	for try := 0; ; try++ {
		out, whole, err := listOnce(d, query)
		if err != nil {
			return nil, fmt.Errorf("read state root: %w", err)
		}
		if whole || try == rereads {
			return out, nil
		}
	}
}

func listOnce(d *db.DB, query func(*db.DB) ([]db.Binding, error)) (out []Binding, whole bool, err error) {
	rows, err := query(d)
	if err != nil || len(rows) == 0 {
		return []Binding{}, true, err
	}
	docs, err := d.LiveList()
	if err != nil {
		return nil, false, err
	}
	out, whole = make([]Binding, 0, len(rows)), true
	for _, row := range rows {
		st, err := decodeRow(row)
		if err != nil {
			return nil, false, err
		}
		st, fits := st.withLive(docs[row.ID])
		out, whole = append(out, st.b), whole && fits
	}
	return out, whole, nil
}

func (s *Store) list() ([]Binding, error) {
	return s.listLive(func(d *db.DB) ([]db.Binding, error) { return d.LiveBindings(s.owner) })
}

// ListForMasterMind is List narrowed to the bindings of one MasterMind, read
// with the filter in the query rather than by listing everything.
func (s *Store) ListForMasterMind(mastermindID string) ([]Binding, error) {
	return s.listLive(func(d *db.DB) ([]db.Binding, error) { return d.LiveBindingsOf(s.owner, mastermindID) })
}

// ListWithCheckRun is List narrowed to the bindings carrying a check run,
// read with the filter in the query rather than by listing everything.
func (s *Store) ListWithCheckRun() ([]Binding, error) {
	return s.listLive(func(d *db.DB) ([]db.Binding, error) { return d.LiveBindingsWithCheckRun(s.owner) })
}
