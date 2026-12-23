package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// What entries say of the rows. Nothing here may read a column or a table that the schema
// marks as local.

type projectFacts struct {
	id, url, label, firstSeen, machine, consent, consentAt string
	stamp                                                  int64
}

func (t *Tx) projectFacts(id string) (*projectFacts, error) {
	p := projectFacts{id: id}
	err := t.queryRow(`SELECT origin_url, label, first_seen, machine, consent, consent_at, stamp FROM project WHERE id = ?`, id).
		Scan(orEmpty{&p.url}, &p.label, &p.firstSeen, &p.machine, orEmpty{&p.consent}, orEmpty{&p.consentAt}, &p.stamp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("db: project %s: %w", id, mapBusy(err))
	}
	return &p, nil
}

func (p projectFacts) value() entry.Project {
	return entry.Project{
		OriginURL: entry.Remote(p.url), Label: p.toldLabel(), Consent: p.consent, ConsentAt: p.consentAt,
		Stamp: hlc.Stamp(p.stamp), FirstSeen: p.firstSeen,
	}
}

// onlyServed reports whether only clients of this server have a project. It is the bare
// repository kept for them, and no more news than their bindings are.
func (t *Tx) onlyServed(id string) (yes bool, err error) {
	if err := t.queryRow(`SELECT EXISTS (SELECT 1 FROM binding WHERE project = ?1 AND owner <> '')
		AND NOT EXISTS (SELECT 1 FROM binding WHERE project = ?1 AND owner = '')`, id).Scan(&yes); err != nil {
		return false, fmt.Errorf("db: bindings of project %s: %w", id, mapBusy(err))
	}
	return yes, nil
}

// setting returns one row of the settings, nil when there is none.
func (t *Tx) setting(key string) (*Setting, error) {
	s, err := scanSetting(t.queryRow(`SELECT `+settingCols+` FROM setting WHERE key = ?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("db: setting %s: %w", key, mapBusy(err))
	}
	return &s, nil
}

func settingValue(was *Setting, s Setting) entry.Setting {
	v := entry.Setting{Value: entry.Text(s.Value), Removed: s.Removed, Stamp: s.Stamp}
	if was != nil {
		v.Replaced = &entry.Edit{Stamp: was.Stamp, Machine: was.Machine}
	}
	return v
}

func (t *Tx) limit(k limitKey) (Limit, error) {
	l, err := scanLimit(t.queryRow(`SELECT `+limitCols+` FROM usage_limit WHERE scope = ? AND subject = ?`, k.scope, k.subject))
	if err != nil {
		return Limit{}, fmt.Errorf("db: limit of %s: %w", k.subject, mapBusy(err))
	}
	return l, nil
}

func limitEntry(l Limit) entry.Limit {
	provider, account, _ := strings.Cut(l.Subject, "@")
	return entry.Limit{
		Provider: provider, Account: account, Entries: entry.Text(l.Value), Cleared: l.Value == nil, Stamp: l.Stamp,
	}
}

func (t *Tx) bindingRow(id string) (Binding, bool, error) {
	return findBinding(t.ctx, t.conn, "binding "+id, `id = ?`, id)
}

func bindingValue(b Binding) entry.Binding {
	return entry.Binding{
		Name: b.Name, Project: b.Project, ProjectURL: entry.Remote(b.ProjectURL), Feature: b.Feature, Ticket: b.Ticket,
		State: b.State, Round: b.Round, MasterMindID: b.MasterMindID, Server: b.Server,
		CreatedAt: formatTime(b.CreatedAt), FinishedAt: timeText(b.FinishedAt),
		LinkMachine: b.LinkMachine, LinkID: b.LinkID, Doc: entry.Text(withToldRemote(b.Doc)), Removed: timeText(b.RemovedAt),
	}
}

func timeText(at *time.Time) string {
	if at == nil {
		return ""
	}
	return formatTime(*at)
}

// doneState is the state of a binding that is finished, and runningStatus that of a chain
// that goes on by itself. Both are persisted values of the packages above, and the copies
// must agree.
const (
	doneState     = "done"
	runningStatus = "running"
)

// stateOf is what of a binding's row decides whether it has news. When the row was last
// saved is no part of it: a save that changes nothing else is no news.
func stateOf(b Binding) *entry.BindingState {
	s := &entry.BindingState{
		Project: b.Project, ProjectURL: b.ProjectURL, Feature: b.Feature, Ticket: b.Ticket,
		Done: b.State == doneState, Removed: b.RemovedAt != nil, Round: b.Round,
	}
	if !s.Done && !s.Removed {
		return s
	}
	v := bindingValue(b)
	doc, _, ok := mapObject([]byte(b.Doc), func(key string, val json.RawMessage) (json.RawMessage, bool) {
		if key == "updated_at" {
			return json.RawMessage("null"), true
		}
		return val, false
	})
	if ok {
		v.Doc = entry.Text(doc)
	}
	s.Content = fmt.Sprintf("%+v", v)
	return s
}

func (t *Tx) roundState(id string, n int) (entry.RoundState, error) {
	s := entry.RoundState{Exists: true}
	// A round that was sent has a prompt in its log, under either name of the kind.
	err := t.queryRow(`SELECT needs_owner, owes_entry,
			EXISTS (SELECT 1 FROM event e WHERE e.binding_id = r.binding_id AND e.round = r.number AND e.kind IN ('prompt', 'plan'))
		FROM round r WHERE binding_id = ? AND number = ?`, id, n).Scan(orEmpty{&s.NeedsOwner}, &s.Owes, &s.Prompted)
	if errors.Is(err, sql.ErrNoRows) {
		return entry.RoundState{}, nil
	}
	if err != nil {
		return s, fmt.Errorf("db: round %d of %s: %w", n, id, mapBusy(err))
	}
	return s, nil
}

// roundValue is the value of a round's entry and the files it names.
func (t *Tx) roundValue(id string, n int, phase entry.Phase) (v entry.Round, files []string, err error) {
	r, err := t.round(id, n)
	if err != nil {
		return v, nil, err
	}
	v.Phase = phase
	if v.Row, err = roundRowJSON(r); err != nil {
		return v, nil, fmt.Errorf("db: round %d of %s: %w", n, id, err)
	}
	if phase != entry.PhaseFinished && phase != entry.PhaseLater {
		return v, nil, nil
	}
	events, err := roundEvents(t.ctx, t.conn, id, n)
	if err != nil {
		return v, nil, err
	}
	for _, e := range events {
		v.Events = append(v.Events, entry.Event{Seq: e.Seq, Entry: entry.Text(withoutLogPath(e.Entry))})
	}
	list, err := roundFiles(t.ctx, t.conn, id, n)
	if err != nil {
		return v, nil, err
	}
	for _, f := range list {
		v.Files = append(v.Files, entry.File{Name: f.Name, Hash: f.Hash, Bytes: f.Bytes, MTime: formatMTime(f.MTime)})
		files = append(files, f.Hash)
	}
	return v, files, nil
}

// roundRowJSON is a round's row as an object of its columns, without the empty ones.
func roundRowJSON(r Round) (json.RawMessage, error) {
	row := map[string]any{}
	for i, v := range roundValues(r) {
		raw, err := entry.Encode(v)
		if err != nil {
			return nil, err
		}
		if string(raw) != "null" {
			row[roundFacts[i]] = raw
		}
	}
	return entry.Encode(row)
}

// withoutLogPath takes out of a log entry where the log of its gate lies on this machine.
// The file is one of the round's and is found by its name.
func withoutLogPath(logEntry string) string {
	if !strings.Contains(logEntry, `"log_path"`) {
		return logEntry
	}
	out, changed, ok := mapObject([]byte(logEntry), func(key string, val json.RawMessage) (json.RawMessage, bool) {
		if key != "gate" {
			return val, false
		}
		gate, changed, ok := mapObject(val, func(key string, val json.RawMessage) (json.RawMessage, bool) {
			if key == "log_path" {
				return nil, true
			}
			return val, false
		})
		if !ok {
			return val, false
		}
		return gate, changed
	})
	if !ok || !changed {
		return logEntry
	}
	return string(out)
}

func (t *Tx) chainState(c chainRecord) (entry.ChainState, error) {
	s := entry.ChainState{
		Status: c.Status, Project: c.project, Feature: c.Feature, Ticket: c.Ticket,
		Over: c.Status != runningStatus, Removed: c.removedAt != "",
	}
	if !s.Over {
		return s, nil
	}
	v, err := t.chainValue(c)
	if err != nil {
		return s, err
	}
	v.UpdatedAt = ""
	content, err := entry.Encode(v)
	if err != nil {
		return s, fmt.Errorf("db: chain %s: %w", c.ID, err)
	}
	s.Content = string(content)
	return s, nil
}

func (t *Tx) chainValue(c chainRecord) (entry.Chain, error) {
	v := entry.Chain{
		Name: c.Name, Status: c.Status, Reason: c.Reason, Phase: c.Phase, Step: c.Step, Parent: c.Parent,
		Plan: c.Plan, Plans: c.Plans, Corrections: c.Corrections, AwaitingMember: c.AwaitingMember, AwaitingRound: c.AwaitingRound,
		Workflow: entry.Text(c.WorkflowJSON), State: entry.Text(withoutStateFolder(c.StateJSON)), Settings: entry.Text(c.SettingsJSON),
		Builder: c.Builder, Reviewer: c.Reviewer, Planner: c.Planner, Security: c.Security, Base: c.Base, Branch: c.Branch,
		Project: c.project, Feature: c.Feature, Ticket: c.Ticket, Server: c.Server, MasterMindID: c.MasterMindID,
		PlanStartCommit: c.PlanStartCommit, CreatedAt: formatTime(c.CreatedAt), UpdatedAt: formatTime(c.UpdatedAt), Removed: c.removedAt,
	}
	members, err := chainMembers(t.ctx, t.conn, c.ID)
	if err != nil {
		return v, err
	}
	for _, m := range members {
		v.Members = append(v.Members, entry.ChainMember{Binding: m.Binding, Actor: m.Actor, Seq: m.Seq})
	}
	events, err := chainEvents(t.ctx, t.conn, c.ID)
	if err != nil {
		return v, err
	}
	for _, e := range events {
		v.Events = append(v.Events, entry.ChainEvent{
			Seq: e.Seq, TS: formatTime(e.TS), Phase: e.Phase, Step: e.Step, Member: e.Member, Round: e.Round,
			Event: entry.Text(withoutStateFolder([]byte(e.Event))), Action: entry.Text(withoutStateFolder([]byte(e.Action))), Reason: e.Reason, Plan: e.Plan,
		})
	}
	checks, err := chainChecks(t.ctx, t.conn, c.ID)
	if err != nil {
		return v, err
	}
	for _, k := range checks {
		v.Checks = append(v.Checks, entry.ChainCheck{
			Run: k.Run, Step: k.Step, Visit: k.Visit, Command: k.Command, Attempt: k.Attempt, Result: k.Result,
			ExitCode: k.ExitCode, DurationMS: k.DurationMS, Note: k.Note, CreatedAt: formatTime(k.CreatedAt),
		})
	}
	return v, nil
}

// tellMachine adds the entry that says which machine writes this list.
func (t *Tx) tellMachine(now time.Time) error {
	v := entry.Machine{State: entry.MachinePresent, Through: map[string]int64{}}
	if err := t.queryRow(`SELECT name, public_key FROM machine WHERE id = ?`, t.machine).Scan(&v.Name, &v.PublicKey); err != nil {
		return fmt.Errorf("db: machine %s: %w", t.machine, mapBusy(err))
	}
	_, err := t.appendEntry(now, entry.KindMachine, t.machine, v, nil)
	return err
}

// tellEverything adds an entry for everything stored that this machine would have told of:
// projects, settings and limits, then its bindings, rounds and chains in the order they
// were made. It reads them one by one, as a machine can have years of them.
func (t *Tx) tellEverything(now time.Time) error {
	rows, err := t.conn.QueryContext(t.ctx, `
		SELECT 1, first_seen AS at, 'project', id, 0 FROM project WHERE machine = ?1
		UNION ALL SELECT 2, '', 'setting', key, 0 FROM setting WHERE machine = ?1
		UNION ALL SELECT 3, '', 'limit', scope || '/' || subject, 0 FROM usage_limit WHERE machine = ?1 AND scope <> '`+ServeScope+`'
		UNION ALL SELECT 4, created_at, 'binding', id, 0 FROM binding WHERE machine = ?1 AND owner = ''
		UNION ALL SELECT 4, MAX(r.started_at, b.created_at), 'round', r.binding_id, r.number
			FROM round r JOIN binding b ON b.id = r.binding_id WHERE b.machine = ?1 AND b.owner = ''
		UNION ALL SELECT 4, created_at, 'chain', id, 0 FROM chain WHERE machine = ?1 AND owner = ''
		ORDER BY 1, 2, 3, 4, 5`, t.machine)
	if err != nil {
		return fmt.Errorf("db: open this machine's list: %w", mapBusy(err))
	}
	type item struct {
		kind entry.Kind
		id   string
		n    int
	}
	all, err := collectRows(rows, func(s rowScanner) (it item, err error) {
		var rank int
		var at, kind string
		err = s.Scan(&rank, &at, &kind, &it.id, &it.n)
		it.kind = entry.Kind(kind)
		return it, err
	})
	if err != nil {
		return fmt.Errorf("db: open this machine's list: %w", mapBusy(err))
	}
	for _, it := range all {
		if err := t.tellStored(now, it.kind, it.id, it.n); err != nil {
			return err
		}
	}
	// Whatever waited for a last file is in what was just told.
	if _, err := t.exec(`UPDATE round SET owes_entry = 0 WHERE owes_entry = 1`); err != nil {
		return fmt.Errorf("db: open this machine's list: %w", mapBusy(err))
	}
	return nil
}

// tellStored adds the entry of one stored thing as it is now.
func (t *Tx) tellStored(now time.Time, kind entry.Kind, id string, n int) error {
	switch kind {
	case entry.KindProject:
		return t.tellProject(now, id, nil)
	case entry.KindSetting:
		return t.tellSetting(now, id, nil)
	case entry.KindLimit:
		scope, subject, _ := strings.Cut(id, "/")
		return t.tellLimit(now, limitKey{scope, subject})
	case entry.KindChain:
		return t.tellChain(now, id, nil)
	}
	row, ok, err := t.bindingRow(id)
	if err != nil || !ok {
		return err
	}
	if kind == entry.KindBinding {
		return t.add(now, entry.KindBinding, id, bindingValue(row), nil)
	}
	is, err := t.roundState(id, n)
	if err != nil {
		return err
	}
	phase, _ := entry.RoundDue(entry.RoundChange{Number: n, After: is, IsOf: *stateOf(row)})
	if phase == "" {
		return nil
	}
	return t.addRound(now, id, n, phase)
}
