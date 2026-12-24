package db

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// The rows that another machine's entries make. Every function takes the machine whose list
// the entry is in, writes rows of that machine alone, and refuses with ErrInvalid what no
// row can hold. What was written is read back for that: a time or a number that cannot be
// read would otherwise fail every later listing.

// arriveRow runs the statements of one arriving thing, naming it in an error.
func (t *Tx) arriveRow(what string, stmts ...arriveStmt) error {
	for _, w := range stmts {
		if _, err := t.exec(w.stmt, w.args...); err != nil {
			return arriveErr(what, err)
		}
	}
	return nil
}

// arriveErr tells a value that the schema refuses, which is no less invalid than one that
// is refused here, from a store that failed.
func arriveErr(what string, err error) error {
	if isConstraint(err) {
		return notStorable(what, err)
	}
	return fmt.Errorf("db: %s: %w", what, mapBusy(err))
}

func isConstraint(err error) bool {
	const constraint = 19
	code, ok := errCode(err)
	return ok && code&0xff == constraint
}

type arriveStmt struct {
	stmt string
	args []any
}

func notStorable(what string, err error) error {
	return fmt.Errorf("db: %s: %w: %w", what, err, ErrInvalid)
}

// writerOf returns the machine that writes a binding or a chain, "" for an id that is new.
func (t *Tx) writerOf(table, id string) (machine, owner string, err error) {
	err = t.queryRow(`SELECT MAX(machine), MAX(owner) FROM `+table+` WHERE id = ?`, id).Scan(orEmpty{&machine}, orEmpty{&owner})
	if err != nil {
		return "", "", fmt.Errorf("db: %s %s: %w", table, id, mapBusy(err))
	}
	return machine, owner, nil
}

func (t *Tx) mayWrite(table, id, machine string) error {
	writer, owner, err := t.writerOf(table, id)
	if err != nil {
		return err
	}
	if id == "" {
		return notStorable(table+" of "+machine, errors.New("it has no id"))
	}
	if writer != "" && (writer != machine || owner != "") {
		return notStorable(table+" "+id, errors.New("another machine writes it"))
	}
	return nil
}

// giveName settles which of the rows of one machine keeps a name on the live list, because
// only one can. The machine itself has one, so it removed the others, but the entry that says so
// can wait for a version that can read it. So a row is live when its last entry that is done says
// so and no later one made another of that name live, which only an entry that waited itself can
// find. removed is when the row of e left the live list, empty for one that is live.
//
// A row that gave its name up left the list with the last that was said of it. When it really
// left is in no entry that can be read, and this is the same on every machine.
func (t *Tx) giveName(table, machine, name string, e entry.Entry, removed string) (string, error) {
	if removed != "" {
		return removed, nil
	}
	later, err := madeEntries(t.ctx, t.conn, table+" "+name+" of "+machine, `e.list = ?4 AND e.kind = ?1 AND e.applied = 1 AND e.number > ?5
		AND e.key IN (SELECT id FROM `+table+` WHERE machine = ?2 AND owner = '' AND name = ?3 AND id <> ?6)`,
		string(e.Kind), machine, name, e.List, e.Number, e.Key)
	if err != nil {
		return "", err
	}
	for _, o := range later {
		var v struct{ Name, Removed string }
		if err := json.Unmarshal(o.Value, &v); err == nil && v.Name == name && v.Removed == "" {
			return formatTime(e.At), nil
		}
	}
	return "", t.takeName(machine, name, e)
}

// takeName takes a name from the rows of a machine that had it before e, which says that the
// row of e is live under it.
func (t *Tx) takeName(machine, name string, e entry.Entry) error {
	table := string(e.Kind)
	return t.arriveRow(table+" "+name+" of "+machine, arriveStmt{`UPDATE ` + table + ` AS o
		SET removed_at = COALESCE((SELECT n.at FROM entry n WHERE n.list = ?6 AND n.kind = ?1 AND n.key = o.id AND n.applied = 1
			ORDER BY n.number DESC LIMIT 1), ?4)
		WHERE machine = ?2 AND owner = '' AND name = ?3 AND id <> ?5 AND removed_at IS NULL`,
		[]any{table, machine, name, formatTime(e.At), e.Key, e.List}})
}

// BindingArrive makes a binding's row what its machine says it is. What only that machine
// knows of it, such as its directory, is left as it is here.
func (t *Tx) BindingArrive(machine string, e entry.Entry, v entry.Binding) error {
	id := e.Key
	what := "binding " + id + " of " + machine
	if err := t.mayWrite("binding", id, machine); err != nil {
		return err
	}
	if _, _, ok := mapObject([]byte(v.Doc), func(_ string, val json.RawMessage) (json.RawMessage, bool) { return val, false }); !ok {
		return notStorable(what, errors.New("its document is no object"))
	}
	if err := t.dropConvertedCopy(machine, id, v); err != nil {
		return err
	}
	removed, err := t.giveName("binding", machine, v.Name, e, v.Removed)
	if err != nil {
		return err
	}
	if err := t.arriveRow(what,
		arriveStmt{`INSERT INTO binding (id, machine, name, project, project_url, feature, ticket, state, round, mastermind_id,
				server, created_at, finished_at, removed_at, doc, link_machine, link_id, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET name = excluded.name, project = excluded.project, project_url = excluded.project_url,
				feature = excluded.feature, ticket = excluded.ticket, state = excluded.state, round = excluded.round,
				mastermind_id = excluded.mastermind_id, server = excluded.server, created_at = excluded.created_at,
				finished_at = excluded.finished_at, removed_at = excluded.removed_at, doc = excluded.doc,
				link_machine = excluded.link_machine, link_id = excluded.link_id, updated_at = excluded.updated_at`,
			[]any{id, machine, v.Name, nullIfEmpty(v.Project), nullIfEmpty(v.ProjectURL), nullIfEmpty(v.Feature), nullIfEmpty(v.Ticket),
				v.State, v.Round, nullIfEmpty(v.MasterMindID), nullIfEmpty(v.Server), v.CreatedAt, nullIfEmpty(v.FinishedAt),
				nullIfEmpty(removed), string(v.Doc), v.LinkMachine, v.LinkID, formatTime(e.At)}}); err != nil {
		return err
	}
	if _, _, err := t.bindingRow(id); err != nil {
		return notStorable(what, err)
	}
	return t.relabelRounds(id)
}

// dropConvertedCopy deletes the copy of a binding that an older relevo got in another way,
// under an id of its own. The entries of the machine that writes the binding take its place.
func (t *Tx) dropConvertedCopy(machine, id string, v entry.Binding) error {
	rows, err := t.conn.QueryContext(t.ctx, `SELECT id FROM binding WHERE machine = ? AND owner = '' AND name = ? AND created_at = ? AND id <> ?
		AND NOT EXISTS (SELECT 1 FROM entry WHERE kind = 'binding' AND key = binding.id)`, machine, v.Name, v.CreatedAt, id)
	if err != nil {
		return fmt.Errorf("db: copies of binding %s: %w", id, mapBusy(err))
	}
	copies, err := collectRows(rows, scanString)
	if err != nil {
		return fmt.Errorf("db: copies of binding %s: %w", id, mapBusy(err))
	}
	for _, old := range copies {
		for _, table := range []string{"served_round", "round_file", "event", "round"} {
			if err := t.arriveRow("copy of binding "+id, arriveStmt{`DELETE FROM ` + table + ` WHERE binding_id = ?`, []any{old}}); err != nil {
				return err
			}
		}
		if err := t.arriveRow("copy of binding "+id, arriveStmt{`DELETE FROM binding WHERE id = ?`, []any{old}}); err != nil {
			return err
		}
	}
	return nil
}

// RoundArrive makes the row of a round what the machine of its binding says it is. row is an
// object of the round's own columns, without the empty ones.
func (t *Tx) RoundArrive(machine, bindingID string, n int, row json.RawMessage) error {
	what := fmt.Sprintf("round %d of %s", n, bindingID)
	if err := t.mayWrite("binding", bindingID, machine); err != nil {
		return err
	}
	if _, ok, err := t.bindingRow(bindingID); err != nil || !ok || n < 1 {
		return errors.Join(err, notStorable(what, errors.New("there is no such round")))
	}
	values, err := roundColumns(row)
	if err != nil {
		return notStorable(what, err)
	}
	args := append([]any{bindingID, n}, values...)
	if _, err := t.exec(arriveRoundSQL, args...); err != nil {
		return arriveErr(what, err)
	}
	is, err := t.round(bindingID, n)
	if err != nil || !ValidOutcome(is.Outcome) {
		return notStorable(what, errors.Join(err, fmt.Errorf("outcome %q", is.Outcome)))
	}
	return nil
}

// ArrivedLog is the log and the files of a round, as its machine told of them at its end.
type ArrivedLog struct {
	Events []Event
	Files  []RoundFile
}

// LogArrive makes the log and the files of a round what the machine of its binding says they
// are. An event that arrives was delivered where it happened, so nothing here may wait for it.
func (t *Tx) LogArrive(machine, bindingID string, n int, log ArrivedLog) error {
	what := fmt.Sprintf("log of round %d of %s", n, bindingID)
	if err := t.mayWrite("binding", bindingID, machine); err != nil {
		return err
	}
	stmts := []arriveStmt{
		{`DELETE FROM event WHERE binding_id = ? AND round = ?`, []any{bindingID, n}},
		{`DELETE FROM round_file WHERE binding_id = ? AND round = ?`, []any{bindingID, n}},
	}
	for _, e := range log.Events {
		if e.Seq < 1 {
			return notStorable(what, fmt.Errorf("it has an event %d", e.Seq))
		}
		stmts = append(stmts, arriveStmt{`INSERT INTO event (binding_id, seq, round, ts, kind, direction, entry, confirmed)
			VALUES (?, ?, ?, ?, ?, ?, ?, 1)`, []any{bindingID, e.Seq, n, formatTime(e.TS), e.Kind, e.Direction, e.Entry}})
	}
	for _, f := range log.Files {
		stmts = append(stmts, arriveStmt{`INSERT INTO round_file (binding_id, name, round, hash, bytes, mtime) VALUES (?, ?, ?, ?, ?, ?)`,
			[]any{bindingID, f.Name, n, f.Hash, f.Bytes, formatMTime(f.MTime)}})
	}
	return t.arriveRow(what, stmts...)
}

// arriveRoundSQL replaces the columns of a round that its entry has and keeps the rest.
var arriveRoundSQL = func() string {
	set := make([]string, len(roundFacts))
	for i, c := range roundFacts {
		set[i] = c + " = excluded." + c
	}
	return `INSERT INTO round (binding_id, number, machine, owner, binding_name, ` + roundLabels + `, ` + strings.Join(roundFacts, ", ") + `)
		SELECT ?1, ?2, machine, owner, name, ` + roundLabels + strings.Repeat(", ?", len(roundFacts)) + ` FROM binding WHERE id = ?1
		ON CONFLICT (binding_id, number) DO UPDATE SET ` + strings.Join(set, ", ")
}()

// roundColumns returns the values of roundFacts from a round's entry.
func roundColumns(row json.RawMessage) ([]any, error) {
	var said map[string]any
	dec := json.NewDecoder(strings.NewReader(string(row)))
	dec.UseNumber()
	if err := dec.Decode(&said); err != nil {
		return nil, err
	}
	if _, ok := said["switches"]; !ok {
		said["switches"] = json.Number("0")
	}
	values := make([]any, len(roundFacts))
	for i, c := range roundFacts {
		switch v := said[c].(type) {
		case nil, string:
			values[i] = v
		case json.Number:
			if whole, err := v.Int64(); err == nil {
				values[i] = whole
				continue
			}
			part, err := v.Float64()
			if err != nil {
				return nil, err
			}
			values[i] = part
		default:
			return nil, fmt.Errorf("%s is no text and no number", c)
		}
	}
	return values, nil
}

// ChainArrive makes a chain, with its members, its trace and its checks, what its machine
// says it is.
func (t *Tx) ChainArrive(machine string, e entry.Entry, v entry.Chain) error {
	id := e.Key
	what := "chain " + id + " of " + machine
	if err := t.mayWrite("chain", id, machine); err != nil {
		return err
	}
	removed, err := t.giveName("chain", machine, v.Name, e, v.Removed)
	if err != nil {
		return err
	}
	stmts := []arriveStmt{
		{arriveChainSQL, []any{id, machine, v.Name, v.Status, v.Reason, v.Phase, v.Step, v.Parent, v.Plan, v.Plans, v.Corrections,
			v.AwaitingMember, v.AwaitingRound, string(v.Workflow), string(v.State), string(v.Settings), v.Builder, v.Reviewer, v.Planner,
			v.Security, v.Base, v.Branch, nullIfEmpty(v.Project), v.Feature, v.Ticket, v.Server, v.MasterMindID, v.PlanStartCommit,
			v.CreatedAt, v.UpdatedAt, nullIfEmpty(removed)}},
	}
	for _, table := range []string{"chain_member", "chain_event"} {
		stmts = append(stmts, arriveStmt{`DELETE FROM ` + table + ` WHERE chain_id = ?`, []any{id}})
	}
	runs := make([]string, len(v.Checks))
	for i, k := range v.Checks {
		runs[i] = fmt.Sprint(k.Run)
	}
	stmts = append(stmts, arriveStmt{`DELETE FROM chain_check WHERE chain_id = ? AND run NOT IN (` + strings.Join(runs, ", ") + `)`, []any{id}})
	for _, m := range v.Members {
		stmts = append(stmts, arriveStmt{`INSERT INTO chain_member (` + chainMemberCols + `) VALUES (?, ?, ?, ?)`,
			[]any{id, m.Binding, m.Actor, m.Seq}})
	}
	for _, e := range v.Events {
		stmts = append(stmts, arriveStmt{`INSERT INTO chain_event (` + chainEventCols + `) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{id, e.Seq, e.TS, e.Phase, e.Step, e.Member, e.Round, string(e.Event), string(e.Action), e.Reason, e.Plan}})
	}
	for _, k := range v.Checks {
		stmts = append(stmts, arriveStmt{`INSERT INTO chain_check (chain_id, run, step, visit, command, attempt, result, exit_code, duration_ms, note, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (chain_id, run) DO UPDATE SET step = excluded.step, visit = excluded.visit, command = excluded.command,
				attempt = excluded.attempt, result = excluded.result, exit_code = excluded.exit_code,
				duration_ms = excluded.duration_ms, note = excluded.note, created_at = excluded.created_at`,
			[]any{id, k.Run, k.Step, k.Visit, k.Command, k.Attempt, k.Result, k.ExitCode, k.DurationMS, k.Note, k.CreatedAt}})
	}
	if err := t.arriveRow(what, stmts...); err != nil {
		return err
	}
	if err := t.readableChain(id); err != nil {
		return notStorable(what, err)
	}
	return nil
}

var arriveChainSQL = func() string {
	cols := strings.Fields(`id machine name status reason phase step parent plan plans corrections awaiting_member awaiting_round
		workflow state settings builder reviewer planner security base branch project feature ticket server mastermind_id
		plan_start_commit created_at updated_at removed_at`)
	var set []string
	for _, c := range cols[2:] {
		set = append(set, c+" = excluded."+c)
	}
	return `INSERT INTO chain (` + strings.Join(cols, ", ") + `) VALUES (` + marks(len(cols)) + `)
		ON CONFLICT (id) DO UPDATE SET ` + strings.Join(set, ", ")
}()

func (t *Tx) readableChain(id string) error {
	if _, _, err := t.chainByID(id); err != nil {
		return err
	}
	_, err := chainEvents(t.ctx, t.conn, id)
	if err == nil {
		_, err = chainChecks(t.ctx, t.conn, id)
	}
	return err
}

// ProjectArrive makes a project what a machine says it is, unless what is here is a newer
// edit. The stamp dates the answer, and where nobody answered the machine's id decides
// alone, so that all machines end with the same row of the several they made.
func (t *Tx) ProjectArrive(machine string, e entry.Entry, v entry.Project) error {
	what := "project " + e.Key
	if _, err := parseTime(v.FirstSeen); err != nil {
		return notStorable(what, err)
	}
	if err := Consent(v.Consent).Valid(); err != nil {
		return err
	}
	if v.Stamp > math.MaxInt64 {
		return notStorable(what, fmt.Errorf("stamp %s does not fit its column", v.Stamp))
	}
	row, err := t.projectFacts(e.Key)
	if err != nil {
		return err
	}
	if row != nil && (entry.Edit{Stamp: hlc.Stamp(row.stamp), Machine: row.machine}).Newer(entry.Edit{Stamp: v.Stamp, Machine: machine}) {
		return nil
	}
	url := v.OriginURL
	if row != nil && entry.Remote(row.url) == url {
		url = row.url
	}
	if url != "" {
		keeps, err := t.giveRemote(what, e.Key, url)
		if err != nil {
			return err
		}
		if !keeps {
			url = ""
		}
	}
	return t.arriveRow(what, arriveStmt{`INSERT INTO project (id, origin_url, label, first_seen, machine, consent, consent_at, stamp)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO UPDATE SET origin_url = excluded.origin_url, label = excluded.label,
			first_seen = excluded.first_seen, machine = excluded.machine, consent = excluded.consent,
			consent_at = excluded.consent_at, stamp = excluded.stamp`,
		[]any{e.Key, nullIfEmpty(url), v.Label, v.FirstSeen, machine, nullIfEmpty(v.Consent), nullIfEmpty(v.ConsentAt), int64(v.Stamp)}})
}

// giveRemote settles whether the project id has a remote, and takes it from any other one
// that had it. One remote is one project. Where two ids have the same, as after a login was
// taken out of it, the one that is made from it has it on every machine, else the lower one.
func (t *Tx) giveRemote(what, id, url string) (keeps bool, err error) {
	rows, err := t.conn.QueryContext(t.ctx, `SELECT id, origin_url FROM project WHERE origin_url IS NOT NULL AND id <> ?`, id)
	if err != nil {
		return false, fmt.Errorf("db: %s: %w", what, mapBusy(err))
	}
	type holder struct{ id, url string }
	others, err := collectRows(rows, func(s rowScanner) (h holder, err error) { return h, s.Scan(&h.id, &h.url) })
	if err != nil {
		return false, fmt.Errorf("db: %s: %w", what, mapBusy(err))
	}
	remote, made := entry.Remote(url), ProjectID("", url, "")
	for _, h := range others {
		if h.url != url && (remote == "" || entry.Remote(h.url) != remote) {
			continue
		}
		if id != made && (h.id == made || h.id < id) {
			return false, nil
		}
		if err := t.arriveRow(what, arriveStmt{`UPDATE project SET origin_url = NULL WHERE id = ?`, []any{h.id}}); err != nil {
			return false, err
		}
	}
	return true, nil
}

// LimitArrive makes the limits of one subject what a machine says they are, unless what is
// here is newer.
func (t *Tx) LimitArrive(machine string, e entry.Entry, v entry.Limit) error {
	scope, subject, ok := strings.Cut(e.Key, "/")
	if !ok || subject == "" || (v.Entries == "") != v.Cleared {
		return notStorable("limit "+e.Key, errors.New("it is not said what is limited"))
	}
	l := Limit{Scope: scope, Subject: subject, Stamp: v.Stamp, Machine: machine, UpdatedAt: e.At}
	if !v.Cleared {
		if !json.Valid([]byte(v.Entries)) {
			return notStorable("limit "+e.Key, errors.New("its entries are no JSON"))
		}
		l.Value = json.RawMessage(v.Entries)
	}
	_, err := t.LimitPut(l)
	return err
}
