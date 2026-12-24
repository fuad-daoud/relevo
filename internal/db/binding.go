package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Binding is one binding's row: its document in two halves, and beside them the
// columns that are searched, sorted or shown without decoding a document.
type Binding struct {
	ID string
	// Machine is the one that writes it. A save takes the handle's own.
	Machine string
	// Owner is the client a server holds it for, empty for a binding of this machine.
	Owner string
	Name  string

	Project, ProjectURL  string
	Feature, Ticket      string
	State                string
	Round                int
	MasterMindID, Server string

	CreatedAt  time.Time
	UpdatedAt  time.Time
	FinishedAt *time.Time
	// RemovedAt is when it left the live list. Its rounds, events and files stay.
	RemovedAt *time.Time

	// Doc is what any machine may read and LocalDoc what stays on the one that wrote
	// it. An empty LocalDoc is another machine's binding.
	Doc, LocalDoc string
	CWD           string

	// LinkMachine and LinkID are the other copy of a binding that a server runs: the
	// machine that holds it and its id there. Empty means it is not linked.
	LinkMachine, LinkID string

	// ServedClosed is the newest round a server holds closed for the owner, and
	// ServedConfirmed the one up to which the owner confirmed them all; 0 is none. A
	// save takes ServedClosed alone: a round is confirmed with ServedConfirm.
	ServedClosed, ServedConfirmed int
}

// machineScope is the WHERE fragment every scoped query carries, with the handle's
// own machine as its one placeholder: the rows that machine writes.
const machineScope = `machine = ?`

const bindingCols = `id, machine, owner, name, project, project_url, feature, ticket, state, round, mastermind_id,
	server, created_at, updated_at, finished_at, removed_at, doc, local_doc, cwd, link_machine, link_id,
	` + servedClosed + `, ` + servedConfirmed

// servedClosed is the newest round that closed for the owner. A binding that ended in
// the middle of a round has a row for that one too, and it has not closed.
const servedClosed = `(SELECT MAX(number) FROM served_round WHERE binding_id = binding.id AND number < binding.round)`

// servedConfirmed is the round up to which the owner has every one.
const servedConfirmed = `(SELECT MAX(number) FROM served_round s WHERE s.binding_id = binding.id AND s.number < binding.round
	AND NOT EXISTS (SELECT 1 FROM served_round w WHERE w.binding_id = binding.id AND w.number <= s.number AND w.confirmed_at IS NULL))`

// archivedAt is when a binding was archived, NULL for one that is live and for one
// that was only taken off the live list. It is one column over a binding row. Every
// document is written without spaces, and no text inside one can hold this key, whose
// quotes it escapes; parsing the document costs a read of all rounds a third more.
const archivedAt = `CASE WHEN binding.removed_at IS NOT NULL AND instr(binding.doc, '"archived":true') > 0 THEN binding.removed_at END`

func scanBinding(s rowScanner) (Binding, error) { return scanBindingWith(s) }

// scanBindingWith scans bindingCols and then whatever more the query selected.
func scanBindingWith(s rowScanner, more ...any) (Binding, error) {
	var b Binding
	err := s.Scan(append([]any{&b.ID, &b.Machine, &b.Owner, &b.Name,
		orEmpty{&b.Project}, orEmpty{&b.ProjectURL}, orEmpty{&b.Feature}, orEmpty{&b.Ticket},
		&b.State, &b.Round, orEmpty{&b.MasterMindID}, orEmpty{&b.Server},
		textTime{&b.CreatedAt}, textTime{&b.UpdatedAt}, textTimePtr{&b.FinishedAt}, textTimePtr{&b.RemovedAt},
		&b.Doc, &b.LocalDoc, &b.CWD, &b.LinkMachine, &b.LinkID,
		orZero[int]{&b.ServedClosed}, orZero[int]{&b.ServedConfirmed}}, more...)...)
	return b, err
}

// findBinding returns the first binding a condition holds for, and whether there is
// one.
func findBinding(ctx context.Context, q queryer, what, where string, args ...any) (Binding, bool, error) {
	return oneBinding(what, q.QueryRowContext(ctx, `SELECT `+bindingCols+` FROM binding WHERE `+where, args...))
}

func oneBinding(what string, row *sql.Row) (Binding, bool, error) {
	b, err := scanBinding(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Binding{}, false, nil
	}
	if err != nil {
		return Binding{}, false, fmt.Errorf("db: %s: %w", what, mapBusy(err))
	}
	return b, true, nil
}

func (d *DB) listBindings(what, where string, args ...any) ([]Binding, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), `SELECT `+bindingCols+` FROM binding WHERE `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("db: %s: %w", what, mapBusy(err))
	}
	out, err := collectRows(rows, scanBinding)
	if err != nil {
		return nil, fmt.Errorf("db: %s: %w", what, mapBusy(err))
	}
	return out, nil
}

// LiveBinding returns owner's live binding of this name on this machine, and whether
// there is one. A name is one live binding for each machine and owner: one database
// holds every owner's bindings, and may hold another machine's.
//
// Every load and every save of a binding asks this, several times a tick for each, and
// parsing the statement costs as much as the rest of a load.
func (d *DB) LiveBinding(owner, name string) (Binding, bool, error) {
	ctx, what := context.Background(), "live binding "+name
	stmt, err := d.liveBinding.on(ctx, d.sqlDB,
		`SELECT `+bindingCols+` FROM binding WHERE `+machineScope+` AND owner = ? AND name = ? AND removed_at IS NULL`)
	if err != nil {
		return Binding{}, false, fmt.Errorf("db: %s: %w", what, mapBusy(err))
	}
	return oneBinding(what, stmt.QueryRowContext(ctx, d.machine, owner, name))
}

// LiveBindings returns owner's live bindings by name.
func (d *DB) LiveBindings(owner string) ([]Binding, error) {
	return d.listBindings("live bindings",
		machineScope+` AND owner = ? AND removed_at IS NULL ORDER BY name ASC`, d.machine, owner)
}

// LiveBindingsOf is LiveBindings narrowed, in the query, to the ones whose document
// names mastermindID, so a caller polling for its own bindings does not read every
// other. '$.planner_id' is the JSON key store.Binding writes MasterMindID under. The
// column of that name may hold another id: the one the session is known by.
func (d *DB) LiveBindingsOf(owner, mastermindID string) ([]Binding, error) {
	return d.listBindings("live bindings of a mastermind", machineScope+` AND owner = ? AND removed_at IS NULL
		AND json_extract(doc, '$.planner_id') = ? ORDER BY name ASC`, d.machine, owner, mastermindID)
}

// LiveBindingsWithCheckRun is LiveBindings narrowed, in the query, to the ones that
// carry a check run, so a sweep that advances checks reads no other. '$.check_run' is
// the JSON key store.Binding writes CheckRun under.
func (d *DB) LiveBindingsWithCheckRun(owner string) ([]Binding, error) {
	return d.listBindings("live bindings with a check run", machineScope+` AND owner = ? AND removed_at IS NULL
		AND json_extract(local_doc, '$.check_run') IS NOT NULL ORDER BY name ASC`, d.machine, owner)
}

// BindingByID returns the binding with this id, live or not and whoever writes it.
func (d *DB) BindingByID(id string) (Binding, bool, error) {
	return findBinding(context.Background(), d.sqlDB, "binding "+id, `id = ?`, id)
}

// RemovedBinding returns owner's binding of this name that left the live list last.
// Two can share a millisecond, so the tie-break is the order they were made in.
func (d *DB) RemovedBinding(owner, name string) (Binding, bool, error) {
	return findBinding(context.Background(), d.sqlDB, "removed binding "+name,
		machineScope+` AND owner = ? AND name = ? AND removed_at IS NOT NULL
			ORDER BY removed_at DESC, rowid DESC LIMIT 1`, d.machine, owner, name)
}

// OwnBinding is a machine's own binding: which machine's, and the id of the server's that it
// is linked to, if any.
type OwnBinding struct{ ID, Machine, LinkID string }

// OwnBindings returns the own bindings of every machine that is known here, live or not. Those
// that a server holds for its clients are not among them.
func (d *DB) OwnBindings() ([]OwnBinding, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), `SELECT id, machine, link_id FROM binding WHERE owner = ''`)
	if err != nil {
		return nil, fmt.Errorf("db: own bindings: %w", mapBusy(err))
	}
	out, err := collectRows(rows, func(s rowScanner) (b OwnBinding, err error) { return b, s.Scan(&b.ID, &b.Machine, &b.LinkID) })
	if err != nil {
		return nil, fmt.Errorf("db: own bindings: %w", mapBusy(err))
	}
	return out, nil
}

// HasArchived reports whether owner archived a binding of this name on this machine.
func (d *DB) HasArchived(owner, name string) (bool, error) {
	var has bool
	if err := d.sqlDB.QueryRowContext(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM binding WHERE `+machineScope+` AND owner = ? AND name = ? AND (`+archivedAt+`) IS NOT NULL)`,
		d.machine, owner, name).Scan(&has); err != nil {
		return false, fmt.Errorf("db: archived binding %q: %w", name, mapBusy(err))
	}
	return has, nil
}

// OtherMachinesBinding returns the binding of this name that the machine called
// label writes, label being a name or an id, and whether there is one: the live one, or
// else the newest. It never returns one of this handle's own machine.
func (d *DB) OtherMachinesBinding(label, name string) (Binding, bool, error) {
	return findBinding(context.Background(), d.sqlDB, "binding "+label+"/"+name,
		`machine <> ? AND owner = '' AND name = ?
			AND (machine = ? OR machine IN (SELECT id FROM machine WHERE name = ?))
			ORDER BY removed_at IS NULL DESC, created_at DESC LIMIT 1`, d.machine, name, label, label)
}

// OtherMachinesBindings returns the live bindings that other machines write, by machine and name.
// Those of a machine that was taken out stay live for ever, and are left out.
func (d *DB) OtherMachinesBindings() ([]Binding, error) {
	return d.listBindings("bindings of other machines", `machine <> ? AND owner = '' AND removed_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM machine m WHERE m.id = binding.machine AND m.removed_at IS NOT NULL) ORDER BY machine, name`, d.machine)
}

// UntoldBindings returns how many bindings each other machine is said to have written that its
// own list, which is here, does not have. An older relevo got them in another way.
func (d *DB) UntoldBindings() (map[string]int, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), `SELECT machine, COUNT(*) FROM binding
		WHERE machine <> ? AND owner = '' AND EXISTS (SELECT 1 FROM list WHERE list.machine = binding.machine)
			AND NOT EXISTS (SELECT 1 FROM entry WHERE kind = 'binding' AND key = binding.id)
		GROUP BY machine`, d.machine)
	if err != nil {
		return nil, fmt.Errorf("db: bindings no machine told of: %w", mapBusy(err))
	}
	out := map[string]int{}
	if _, err := collectRows(rows, func(s rowScanner) (id string, err error) {
		n := 0
		err = s.Scan(&id, &n)
		out[id] = n
		return id, err
	}); err != nil {
		return nil, fmt.Errorf("db: bindings no machine told of: %w", mapBusy(err))
	}
	return out, nil
}

// BindingCounts returns how many bindings of this machine are live and how many are archived.
func (d *DB) BindingCounts() (live, archived int, err error) {
	if err := d.sqlDB.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FILTER (WHERE removed_at IS NULL), COUNT(`+archivedAt+`) FROM binding WHERE `+machineScope, d.machine).Scan(&live, &archived); err != nil {
		return 0, 0, fmt.Errorf("db: binding counts: %w", mapBusy(err))
	}
	return live, archived, nil
}

// BindingRevision is what a tick compares to know that a live binding did not change:
// its documents and the extents of its log and of its files, cheap enough to read
// every tick, plus the admitted-unconfirmed entry count, which no extent moves.
type BindingRevision struct {
	Doc, LocalDoc                 string
	ServedClosed, ServedConfirmed int
	EventCount                    int
	EventMaxSeq                   int
	FileCount                     int
	FileMaxName                   string
	// AdmitsOpen is how many mastermind-bound entries a push route admitted and has
	// not confirmed. Admit and confirm change an entry in place, so the extents miss
	// them, and a caller that decides whether an admitted payload still needs its
	// settle needs the count beside them. 'to_planner' is store.DirToMasterMind's
	// persisted value: both copies must agree.
	AdmitsOpen int
	// RoundsOwing is how many rounds owe an entry that waits for a file.
	RoundsOwing int
}

// BindingRevision reads owner's live binding of this name in one query. ok is false
// when there is none. The extents are counts, not content: a growing log and a round
// being sealed both move them, and nothing else does.
func (d *DB) BindingRevision(owner, name string) (r BindingRevision, ok bool, err error) {
	err = d.sqlDB.QueryRowContext(context.Background(), `SELECT doc, local_doc,
			`+servedClosed+`, `+servedConfirmed+`,
			(SELECT COUNT(*) FROM event WHERE binding_id = binding.id),
			(SELECT MAX(seq) FROM event WHERE binding_id = binding.id),
			(SELECT COUNT(*) FROM round_file WHERE binding_id = binding.id),
			(SELECT MAX(name) FROM round_file WHERE binding_id = binding.id),
			(SELECT COUNT(*) FROM event WHERE binding_id = binding.id AND confirmed = 0
				AND direction = 'to_planner' AND admitted_at IS NOT NULL),
			(SELECT COUNT(*) FROM round WHERE binding_id = binding.id AND owes_entry = 1)
		FROM binding WHERE `+machineScope+` AND owner = ? AND name = ? AND removed_at IS NULL`,
		d.machine, owner, name).Scan(&r.Doc, &r.LocalDoc, orZero[int]{&r.ServedClosed}, orZero[int]{&r.ServedConfirmed},
		&r.EventCount, orZero[int]{&r.EventMaxSeq}, &r.FileCount, orEmpty{&r.FileMaxName}, &r.AdmitsOpen,
		&r.RoundsOwing)
	if errors.Is(err, sql.ErrNoRows) {
		return BindingRevision{}, false, nil
	}
	if err != nil {
		return BindingRevision{}, false, fmt.Errorf("db: binding revision %q: %w", name, mapBusy(err))
	}
	return r, true, nil
}
