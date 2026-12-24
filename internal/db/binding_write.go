package db

import (
	"errors"
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/entry"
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
	// Unsettled are the closed rounds with a file that is still being written, and Settled
	// those whose last one is done. News of a round that closed before waits for its last
	// file, so that it is told once.
	Unsettled, Settled []int
}

// BindingSave writes w. A round's columns that repeat the binding's come from the
// binding's row, for every round the binding has.
func (t *Tx) BindingSave(w BindingWrite) error {
	id := w.Binding.ID
	if id == "" {
		return fmt.Errorf("db: save binding %q: it has no id: %w", w.Binding.Name, ErrInvalid)
	}
	b, err := t.touchBinding(id)
	if err != nil {
		return err
	}
	b.unsettled = append(b.unsettled, w.Unsettled...)
	for _, n := range w.Settled {
		if _, err := t.touchRound(id, n); err != nil {
			return err
		}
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
	changed := map[int]bool{}
	for _, e := range w.Events {
		if err := t.appendEvent(id, e); err != nil {
			return err
		}
		changed[max(e.Round, 1)] = true
	}
	for _, f := range w.Files {
		_, written, err := t.roundFilePut(id, f)
		if err != nil {
			return err
		}
		changed[f.Round] = changed[f.Round] || written
	}
	for _, r := range w.Rounds {
		written, err := t.putRound(id, r)
		if err != nil {
			return err
		}
		changed[r.Number] = changed[r.Number] || written
	}
	// What a client confirmed was the round as it was, and it has to take the rest too
	// before the server may delete any of it.
	for round, yes := range changed {
		if !yes {
			continue
		}
		if err := t.ServedUnconfirm(id, round); err != nil {
			return err
		}
	}
	if w.Binding.State == "done" {
		return t.HoldEveryRound(id, time.Now())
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
	// and not what the document remembers. Leaving the live list is BindingRemove's, and
	// only a new row may begin off it.
	res, err := t.exec(`INSERT INTO binding (id, machine, owner, name, project, project_url, feature, ticket, state, round,
			mastermind_id, server, created_at, updated_at, finished_at, doc, local_doc, cwd, link_machine, link_id, removed_at)
		VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10,
			COALESCE((SELECT id FROM session WHERE machine = ?2 AND harness_kind = ?18 AND session_id = ?19), ?11),
			?12, ?13, ?14, CASE WHEN ?9 = 'done' THEN ?14 END, ?15, ?16, ?17, ?20, ?21, ?22)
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
		b.LinkMachine, b.LinkID, timeOrNull(b.RemovedAt))
	if err != nil {
		return fmt.Errorf("db: save binding %q: %w", b.Name, mapBusy(err))
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return fmt.Errorf("db: save binding %q: another machine writes it: %w", b.Name, errors.Join(ErrInvalid, err))
	}
	if err := t.holdClosed(b, updatedAt); err != nil {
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
	if _, err := t.touchBinding(id); err != nil {
		return err
	}
	if _, err := t.exec(`UPDATE binding SET removed_at = ? WHERE id = ? AND `+machineScope+` AND removed_at IS NULL`,
		formatTime(at), id, t.machine); err != nil {
		return fmt.Errorf("db: remove binding %s: %w", id, mapBusy(err))
	}
	return t.HoldEveryRound(id, at)
}

// ErrNotPurgeable refuses to delete a binding that nobody else is known to have.
var ErrNotPurgeable = errors.New("only a removed binding a server held for a client, and whose rounds the client has, can be deleted")

// BindingPurge deletes a binding and everything that belongs to it. It is for a server
// alone, where the client's machine has the history: a binding without an owner, one
// that is still live and one with any round not confirmed, or not even waited for, are
// refused. Its files stay in the files folder, where another row may name them, and its
// project where something else is of it.
func (t *Tx) BindingPurge(id string) error {
	var may bool
	if err := t.queryRow(`SELECT EXISTS (SELECT 1 FROM binding WHERE id = ?1 AND machine = ?2 AND owner <> '' AND removed_at IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM served_round WHERE binding_id = ?1 AND confirmed_at IS NULL)
			AND NOT EXISTS (SELECT 1 FROM (`+everyRound+`) r WHERE r.binding_id = ?1 AND NOT EXISTS (
				SELECT 1 FROM served_round s WHERE s.binding_id = ?1 AND s.number = r.number)))`,
		id, t.machine).Scan(&may); err != nil {
		return fmt.Errorf("db: purge binding %s: %w", id, mapBusy(err))
	}
	if !may {
		return fmt.Errorf("db: purge binding %s: %w", id, ErrNotPurgeable)
	}
	var project string
	if err := t.queryRow(`SELECT COALESCE(project, '') FROM binding WHERE id = ?`, id).Scan(&project); err != nil {
		return fmt.Errorf("db: purge binding %s: %w", id, mapBusy(err))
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
	return t.projectPurge(project)
}

// projectPurge deletes a project that only the bindings of clients had, once the last of
// them is gone. Without a binding nothing says any more whose it was, and it would be told
// of as this machine's own.
//
// One that was told of stays, and so does one with a remote: a rename can put a client's
// binding there, and the row and its answer are then of whoever else has that repository.
func (t *Tx) projectPurge(id string) error {
	if told, err := t.toldByAny(entry.KindProject, id); err != nil || told {
		return err
	}
	for _, stmt := range []string{
		`DELETE FROM project_dir WHERE project_id = (SELECT id FROM project WHERE id = ?1 AND origin_url IS NULL)
			AND NOT EXISTS (SELECT 1 FROM binding WHERE project = ?1)`,
		`DELETE FROM project WHERE id = ?1 AND origin_url IS NULL
			AND NOT EXISTS (SELECT 1 FROM binding WHERE project = ?1)`,
	} {
		if _, err := t.exec(stmt, id); err != nil {
			return fmt.Errorf("db: purge project %s: %w", id, mapBusy(err))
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
	if _, err := t.touchBinding(id); err != nil {
		return err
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
