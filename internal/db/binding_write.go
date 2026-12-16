package db

import (
	"errors"
	"fmt"
	"time"
)

// BindingWrite is one save of a binding: its row, and the rounds, log entries and
// files that came with it. They are written together or not at all.
type BindingWrite struct {
	// Binding is the row. One that has only an id leaves the stored row as it is, for
	// a save that adds to the binding and does not change it.
	Binding Binding
	// Session is the harness session the binding answers to, nil when it names none.
	Session *Session
	Rounds  []Round
	Events  []Event
	// Files name contents that are in the files folder already, flushed and held.
	Files []RoundFile
}

// BindingSave writes w. A round's columns that repeat the binding's come from the
// binding's row, for every round the binding has.
func (t *Tx) BindingSave(w BindingWrite) error {
	id := w.Binding.ID
	if id == "" {
		return fmt.Errorf("db: save binding %q: it has no id: %w", w.Binding.Name, ErrInvalid)
	}
	if w.Session != nil {
		if err := t.sessionKnown(*w.Session); err != nil {
			return err
		}
	}
	if w.Binding.Doc != "" {
		if err := t.putBinding(w.Binding, w.Session); err != nil {
			return err
		}
	}
	for _, e := range w.Events {
		if err := t.appendEvent(id, e); err != nil {
			return err
		}
	}
	for _, f := range w.Files {
		if _, err := t.RoundFilePut(id, f); err != nil {
			return err
		}
	}
	for _, r := range w.Rounds {
		if err := t.putRound(id, r); err != nil {
			return err
		}
	}
	return nil
}

func (t *Tx) putBinding(b Binding, s *Session) error {
	if b.Name == "" || b.CreatedAt.IsZero() {
		return fmt.Errorf("db: save binding %s: a name and a creation time are required: %w", b.ID, ErrInvalid)
	}
	if s == nil {
		s = &Session{}
	}
	updatedAt := b.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now()
	}
	// What says whose and which binding it is, and when it was made, never changes. Nor
	// does its project here: an id that was given once follows the repository's rename
	// and not what the document remembers.
	res, err := t.exec(`INSERT INTO binding (id, machine, owner, name, project, project_url, feature, ticket, state, round,
			mastermind_id, server, created_at, updated_at, finished_at, doc, local_doc, cwd, link_machine, link_id)
		VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10,
			COALESCE((SELECT id FROM session WHERE machine = ?2 AND harness_kind = ?18 AND session_id = ?19), ?11),
			?12, ?13, ?14, CASE WHEN ?9 = 'done' THEN ?14 END, ?15, ?16, ?17, ?20, ?21)
		ON CONFLICT (id) DO UPDATE SET
			project = COALESCE(excluded.project, project), project_url = COALESCE(excluded.project_url, project_url),
			feature = excluded.feature, ticket = excluded.ticket, state = excluded.state, round = excluded.round,
			mastermind_id = excluded.mastermind_id, server = excluded.server, updated_at = excluded.updated_at,
			finished_at = CASE WHEN excluded.state = 'done' THEN COALESCE(finished_at, excluded.finished_at) END,
			doc = excluded.doc, local_doc = excluded.local_doc, cwd = excluded.cwd,
			link_machine = excluded.link_machine, link_id = excluded.link_id
		WHERE binding.machine = excluded.machine`,
		b.ID, t.machine, b.Owner, b.Name, nullIfEmpty(b.Project), nullIfEmpty(b.ProjectURL),
		nullIfEmpty(b.Feature), nullIfEmpty(b.Ticket), b.State, b.Round, nullIfEmpty(b.MasterMindID), nullIfEmpty(b.Server),
		formatTime(b.CreatedAt), formatTime(updatedAt), b.Doc, localDocOf(b), b.CWD, s.HarnessKind, s.SessionID,
		b.LinkMachine, b.LinkID)
	if err != nil {
		return fmt.Errorf("db: save binding %q: %w", b.Name, mapBusy(err))
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return fmt.Errorf("db: save binding %q: another machine writes it: %w", b.Name, errors.Join(ErrInvalid, err))
	}
	if err := t.putServedRounds(b, updatedAt); err != nil {
		return err
	}
	return t.relabelRounds(b.ID)
}

// localDocOf is b's local half, which a binding of this machine always has.
func localDocOf(b Binding) string {
	if b.LocalDoc == "" {
		return "{}"
	}
	return b.LocalDoc
}

// putServedRounds records the round that closed for the owner, and that the owner has
// every round up to the confirmed one.
func (t *Tx) putServedRounds(b Binding, at time.Time) error {
	for _, n := range []int{b.ServedClosed, b.ServedConfirmed} {
		if n < 1 {
			continue
		}
		if _, err := t.exec(`INSERT INTO served_round (binding_id, number, closed_at, manifest) VALUES (?, ?, ?, '')
			ON CONFLICT (binding_id, number) DO NOTHING`, b.ID, n, formatTime(at)); err != nil {
			return fmt.Errorf("db: save binding %q: served round %d: %w", b.Name, n, mapBusy(err))
		}
	}
	if b.ServedConfirmed < 1 {
		return nil
	}
	if _, err := t.exec(`UPDATE served_round SET confirmed_at = ?, confirmed_by = ?
		WHERE binding_id = ? AND number <= ? AND confirmed_at IS NULL`,
		formatTime(at), nullIfEmpty(b.Owner), b.ID, b.ServedConfirmed); err != nil {
		return fmt.Errorf("db: save binding %q: confirmed round %d: %w", b.Name, b.ServedConfirmed, mapBusy(err))
	}
	return nil
}

// roundLabels are the columns every round of a binding repeats from it.
const roundLabels = `project, project_url, feature, ticket, mastermind_id, server`

// relabelRounds gives every round of a binding the labels its row has now, writing
// only the rounds that have others.
func (t *Tx) relabelRounds(id string) error {
	if _, err := t.exec(`UPDATE round SET (`+roundLabels+`) = (SELECT `+roundLabels+` FROM binding WHERE id = ?1)
		WHERE binding_id = ?1 AND EXISTS (SELECT 1 FROM binding b WHERE b.id = ?1 AND (
			b.project IS NOT round.project OR b.project_url IS NOT round.project_url OR b.feature IS NOT round.feature
			OR b.ticket IS NOT round.ticket OR b.mastermind_id IS NOT round.mastermind_id OR b.server IS NOT round.server))`,
		id); err != nil {
		return fmt.Errorf("db: label the rounds of %s: %w", id, mapBusy(err))
	}
	return nil
}

// BindingRemove takes a binding off the live list, which frees its name. Every row
// stays. One that is not live on this machine is left as it is.
func (t *Tx) BindingRemove(id string, at time.Time) error {
	if _, err := t.exec(`UPDATE binding SET removed_at = ? WHERE id = ? AND `+machineScope+` AND removed_at IS NULL`,
		formatTime(at), id, t.machine); err != nil {
		return fmt.Errorf("db: remove binding %s: %w", id, mapBusy(err))
	}
	return nil
}

// ErrNotPurgeable refuses to delete a binding that nobody else is known to have.
var ErrNotPurgeable = errors.New("only a removed binding a server held for a client, and whose rounds the client has, can be deleted")

// BindingPurge deletes a binding and everything that belongs to it. It is for a server
// alone, where the client's machine has the history: a binding without an owner, one
// that is still live and one with a closed round its owner has not confirmed are
// refused. Its files stay in the files folder, where another row may name them.
func (t *Tx) BindingPurge(id string) error {
	var may bool
	if err := t.queryRow(`SELECT EXISTS (SELECT 1 FROM binding WHERE id = ?1 AND machine = ?2 AND owner <> '' AND removed_at IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM served_round WHERE binding_id = ?1 AND confirmed_at IS NULL))`,
		id, t.machine).Scan(&may); err != nil {
		return fmt.Errorf("db: purge binding %s: %w", id, mapBusy(err))
	}
	if !may {
		return fmt.Errorf("db: purge binding %s: %w", id, ErrNotPurgeable)
	}
	for _, stmt := range []string{
		`DELETE FROM served_round WHERE binding_id = ?`,
		`DELETE FROM round_file WHERE binding_id = ?`,
		`DELETE FROM event WHERE binding_id = ?`,
		`DELETE FROM round WHERE binding_id = ?`,
		`DELETE FROM binding WHERE id = ?`,
	} {
		if _, err := t.exec(stmt, id); err != nil {
			return fmt.Errorf("db: purge binding %s: %w", id, mapBusy(err))
		}
	}
	return nil
}

// BindingRelabel changes the labels that are not nil, in the binding's columns, its
// document and all its rounds. An empty project or url is none.
func (t *Tx) BindingRelabel(id string, project, url, feature, ticket *string) error {
	var doc string
	if err := t.queryRow(`SELECT doc FROM binding WHERE id = ? AND `+machineScope, id, t.machine).Scan(&doc); err != nil {
		return fmt.Errorf("db: relabel binding %s: %w", id, mapBusy(err))
	}
	next := relabelDoc([]byte(doc), url, feature, ticket)
	if _, err := t.exec(`UPDATE binding SET doc = ?2,
			project = CASE WHEN ?3 THEN ?4 ELSE project END, project_url = CASE WHEN ?5 THEN ?6 ELSE project_url END,
			feature = CASE WHEN ?7 THEN ?8 ELSE feature END, ticket = CASE WHEN ?9 THEN ?10 ELSE ticket END
		WHERE id = ?1`, id, string(next),
		project != nil, labelValue(project), url != nil, labelValue(url),
		feature != nil, labelValue(feature), ticket != nil, labelValue(ticket)); err != nil {
		return fmt.Errorf("db: relabel binding %s: %w", id, mapBusy(err))
	}
	return t.relabelRounds(id)
}

func labelValue(s *string) any {
	if s == nil {
		return nil
	}
	return nullIfEmpty(*s)
}
