package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Chains are durable state: one chains row per chain plus its append-only
// chain_event trace. Membership lives in the row's four member columns, so a
// closing binding finds its chain with one indexed lookup.

// ChainRow is one chains row: the state machine's state, the resolved
// settings, the plan copies the chain holds, and the names of its builder,
// reviewer, planner and security bindings.
type ChainRow struct {
	ID             string
	Machine        string
	Owner          string
	Name           string
	Status         string
	Reason         string
	Phase          string
	Step           string
	Plan           int
	Plans          int
	Corrections    int
	PlanPathsJSON  []byte
	SettingsJSON   []byte
	AwaitingMember string
	AwaitingRound  int
	Builder        string
	Reviewer       string
	Planner        string
	Security       string
	Base           string
	Branch         string
	Repo           string
	Worktree       string
	Feature        string
	Ticket         string
	Server         string
	MasterMindID   string
	// PlanStartCommit is the commit the chain's current plan started at; ""
	// when the chain has no recorded start.
	PlanStartCommit string
	// WorkflowJSON is the chain's stored workflow definition and StateJSON its
	// engine state; both are "" when the chain stores neither. Parent names a
	// fork's parent chain.
	WorkflowJSON []byte
	StateJSON    []byte
	Parent       string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// ChainEventRow is one chain_event row: the transition the trace shows. Event
// and Action are the JSON the chain package encodes; Reason carries a halt
// reason when there is one.
type ChainEventRow struct {
	ChainID string
	Seq     int
	TS      time.Time
	Phase   string
	Step    string
	Member  string
	Round   int
	Plan    int
	Event   string
	Action  string
	Reason  string
}

// Valid reports whether the row carries what a chain needs: an id, a name, a
// status, a phase and a step, at least one plan, and a plan index inside the
// plan list. Every other column has a stored default.
func (c ChainRow) Valid() error {
	for _, f := range []struct{ name, value string }{
		{"id", c.ID},
		{"name", c.Name},
		{"status", c.Status},
		{"phase", c.Phase},
		{"step", c.Step},
	} {
		if f.value == "" {
			return fmt.Errorf("db: chain %s is empty: %w", f.name, ErrInvalid)
		}
	}
	if c.Plans < 1 {
		return fmt.Errorf("db: chain %q has %d plans, want at least 1: %w", c.Name, c.Plans, ErrInvalid)
	}
	if c.Plan < 1 || c.Plan > c.Plans {
		return fmt.Errorf("db: chain %q has plan %d of %d: %w", c.Name, c.Plan, c.Plans, ErrInvalid)
	}
	return nil
}

const chainCols = `id, machine, owner, name, status, reason, phase, step, plan, plans, plan_paths, corrections,
	awaiting_member, awaiting_round, settings, builder, reviewer, planner, security,
	base, branch, repo, worktree, feature, ticket, server, mastermind_id, created_at, updated_at, plan_start_commit,
	workflow, state, parent`

func scanChain(s rowScanner) (ChainRow, error) {
	var c ChainRow
	var planPaths, settings, createdAt, updatedAt string
	var workflow, state string
	if err := s.Scan(&c.ID, &c.Machine, &c.Owner, &c.Name, &c.Status, &c.Reason, &c.Phase, &c.Step,
		&c.Plan, &c.Plans, &planPaths, &c.Corrections, &c.AwaitingMember, &c.AwaitingRound, &settings,
		&c.Builder, &c.Reviewer, &c.Planner, &c.Security, &c.Base, &c.Branch, &c.Repo, &c.Worktree,
		&c.Feature, &c.Ticket, &c.Server, &c.MasterMindID, &createdAt, &updatedAt, &c.PlanStartCommit,
		&workflow, &state, &c.Parent); err != nil {
		return ChainRow{}, err
	}
	c.PlanPathsJSON = []byte(planPaths)
	c.SettingsJSON = []byte(settings)
	c.WorkflowJSON = []byte(workflow)
	c.StateJSON = []byte(state)

	var err error
	if c.CreatedAt, err = parseTime(createdAt); err != nil {
		return ChainRow{}, fmt.Errorf("parse created_at: %w", err)
	}
	if c.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return ChainRow{}, fmt.Errorf("parse updated_at: %w", err)
	}
	return c, nil
}

// ChainGet returns owner's chain named name of this handle's machine, and
// whether it was found.
func (d *DB) ChainGet(owner, name string) (ChainRow, bool, error) {
	c, err := scanChain(d.sqlDB.QueryRowContext(context.Background(),
		`SELECT `+chainCols+` FROM chains WHERE `+machineScope+` AND owner = ? AND name = ?`,
		d.machine, owner, name))
	if errors.Is(err, sql.ErrNoRows) {
		return ChainRow{}, false, nil
	}
	if err != nil {
		return ChainRow{}, false, fmt.Errorf("db: chain get %s/%q: %w", owner, name, mapBusy(err))
	}
	return c, true, nil
}

// ChainGetByMember returns owner's chain that names member in any of its four
// member columns, and whether it was found. The per-column indexes back the
// OR.
func (d *DB) ChainGetByMember(owner, member string) (ChainRow, bool, error) {
	c, ok, err := d.chainByMemberTable(owner, member)
	if err != nil || ok {
		return c, ok, err
	}
	c, err = scanChain(d.sqlDB.QueryRowContext(context.Background(),
		`SELECT `+chainCols+` FROM chains
			WHERE `+machineScope+` AND owner = ? AND (builder = ? OR reviewer = ? OR planner = ? OR security = ?)
			LIMIT 1`,
		d.machine, owner, member, member, member, member))
	if errors.Is(err, sql.ErrNoRows) {
		return ChainRow{}, false, nil
	}
	if err != nil {
		return ChainRow{}, false, fmt.Errorf("db: chain by member %s/%q: %w", owner, member, mapBusy(err))
	}
	return c, true, nil
}

// chainByMemberTable resolves a member through chain_member. It finds nothing for a
// chain written with its members in the chain's own columns, so the caller falls
// back to those.
func (d *DB) chainByMemberTable(owner, member string) (ChainRow, bool, error) {
	c, err := scanChain(d.sqlDB.QueryRowContext(context.Background(),
		`SELECT `+chainCols+` FROM chains JOIN chain_member m ON m.chain_id = chains.id
			WHERE `+machineScope+` AND chains.owner = ? AND m.binding = ?
			LIMIT 1`,
		d.machine, owner, member))
	if errors.Is(err, sql.ErrNoRows) {
		return ChainRow{}, false, nil
	}
	if err != nil {
		return ChainRow{}, false, fmt.Errorf("db: chain by member table %s/%q: %w", owner, member, mapBusy(err))
	}
	return c, true, nil
}

// ChainList returns owner's chains by name.
func (d *DB) ChainList(owner string) ([]ChainRow, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(),
		`SELECT `+chainCols+` FROM chains WHERE `+machineScope+` AND owner = ? ORDER BY name ASC`,
		d.machine, owner)
	if err != nil {
		return nil, fmt.Errorf("db: chain list: %w", mapBusy(err))
	}
	out, err := collectRows(rows, scanChain)
	if err != nil {
		return nil, fmt.Errorf("db: chain list: %w", mapBusy(err))
	}
	return out, nil
}

const chainEventCols = `chain_id, seq, ts, phase, step, member, round, event, action, reason, plan`

// ChainEvents returns chain id's trace rows in seq order.
func (d *DB) ChainEvents(id string) ([]ChainEventRow, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(),
		`SELECT `+chainEventCols+` FROM chain_event WHERE chain_id = ? ORDER BY seq ASC`, id)
	if err != nil {
		return nil, fmt.Errorf("db: chain events %s: %w", id, mapBusy(err))
	}
	out, err := collectRows(rows, scanChainEvent)
	if err != nil {
		return nil, fmt.Errorf("db: chain events %s: %w", id, mapBusy(err))
	}
	return out, nil
}

func scanChainEvent(s rowScanner) (ChainEventRow, error) {
	var e ChainEventRow
	var ts string
	if err := s.Scan(&e.ChainID, &e.Seq, &ts, &e.Phase, &e.Step, &e.Member, &e.Round,
		&e.Event, &e.Action, &e.Reason, &e.Plan); err != nil {
		return ChainEventRow{}, err
	}

	var err error
	if e.TS, err = parseTime(ts); err != nil {
		return ChainEventRow{}, fmt.Errorf("parse chain event ts: %w", err)
	}
	return e, nil
}

// ChainPut inserts or updates the live row for c.Owner and c.Name. A hit keeps
// the row's id and created_at, and takes c's other columns; the name is the
// lookup key and never moves.
func (t *Tx) ChainPut(c ChainRow) error {
	if err := c.Valid(); err != nil {
		return err
	}
	updatedAt := c.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now()
	}
	createdAt := c.CreatedAt
	if createdAt.IsZero() {
		createdAt = updatedAt
	}

	var id string
	err := t.queryRow(`SELECT id FROM chains WHERE `+machineScope+` AND owner = ? AND name = ?`,
		t.machine, c.Owner, c.Name).Scan(&id)
	switch {
	case err == nil:
		return t.updateChain(id, c, updatedAt)
	case errors.Is(err, sql.ErrNoRows):
		return t.insertChain(c, createdAt, updatedAt)
	default:
		return fmt.Errorf("db: chain put %q: select: %w", c.Name, mapBusy(err))
	}
}

func (t *Tx) updateChain(id string, c ChainRow, updatedAt time.Time) error {
	if _, err := t.exec(`UPDATE chains SET owner = ?, status = ?, reason = ?, phase = ?, step = ?,
			plan = ?, plans = ?, plan_paths = ?, corrections = ?, awaiting_member = ?, awaiting_round = ?, settings = ?,
			builder = ?, reviewer = ?, planner = ?, security = ?, base = ?, branch = ?, repo = ?, worktree = ?,
			feature = ?, ticket = ?, server = ?, mastermind_id = ?, plan_start_commit = ?, updated_at = ?,
			workflow = ?, state = ?, parent = ? WHERE id = ?`,
		c.Owner, c.Status, c.Reason, c.Phase, c.Step,
		c.Plan, c.Plans, string(c.PlanPathsJSON), c.Corrections, c.AwaitingMember, c.AwaitingRound, string(c.SettingsJSON),
		c.Builder, c.Reviewer, c.Planner, c.Security, c.Base, c.Branch, c.Repo, c.Worktree,
		c.Feature, c.Ticket, c.Server, c.MasterMindID, c.PlanStartCommit, formatTime(updatedAt),
		string(c.WorkflowJSON), string(c.StateJSON), c.Parent, id); err != nil {
		return fmt.Errorf("db: chain put %q: update: %w", c.Name, mapBusy(err))
	}
	return nil
}

func (t *Tx) insertChain(c ChainRow, createdAt, updatedAt time.Time) error {
	if _, err := t.exec(`INSERT INTO chains (`+chainCols+`)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		c.ID, t.machine, c.Owner, c.Name, c.Status, c.Reason, c.Phase, c.Step, c.Plan, c.Plans,
		string(c.PlanPathsJSON), c.Corrections, c.AwaitingMember, c.AwaitingRound, string(c.SettingsJSON),
		c.Builder, c.Reviewer, c.Planner, c.Security, c.Base, c.Branch, c.Repo, c.Worktree,
		c.Feature, c.Ticket, c.Server, c.MasterMindID, formatTime(createdAt), formatTime(updatedAt), c.PlanStartCommit,
		string(c.WorkflowJSON), string(c.StateJSON), c.Parent); err != nil {
		return fmt.Errorf("db: chain put %q: insert: %w", c.Name, mapBusy(err))
	}
	return nil
}

// ChainDelete removes owner's chain named name, with its trace and its member
// and check rows. The trace goes with the row, through its foreign key. The
// member and check rows have none, so they are deleted first, while the chain
// row still names them.
func (t *Tx) ChainDelete(owner, name string) error {
	if err := t.chainDeleteChildren(owner, name, []string{"chain_member", "chain_check"}); err != nil {
		return err
	}
	if _, err := t.exec(`DELETE FROM chains WHERE `+machineScope+` AND owner = ? AND name = ?`,
		t.machine, owner, name); err != nil {
		return fmt.Errorf("db: chain delete %q: %w", name, mapBusy(err))
	}
	return nil
}

func (t *Tx) chainDeleteChildren(owner, name string, tables []string) error {
	scope := `SELECT id FROM chains WHERE ` + machineScope + ` AND owner = ? AND name = ?`
	for _, table := range tables {
		if _, err := t.exec(`DELETE FROM `+table+` WHERE chain_id IN (`+scope+`)`, t.machine, owner, name); err != nil {
			return fmt.Errorf("db: chain delete %q: %s: %w", name, table, mapBusy(err))
		}
	}
	return nil
}

// ChainEventPut stores one trace row under the seq the row names, and reports
// whether it was new. A mirror keeps the server's own seqs, so the row cannot
// be allocated here; a seq already stored is left as it is, which is what
// makes a re-copy a no-op.
func (t *Tx) ChainEventPut(id string, e ChainEventRow) (bool, error) {
	res, err := t.exec(`INSERT OR IGNORE INTO chain_event (chain_id, seq, ts, phase, step, member, round, event, action, reason, plan)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, e.Seq, formatTime(e.TS), e.Phase, e.Step, e.Member, e.Round, e.Event, e.Action, e.Reason, e.Plan)
	if err != nil {
		return false, fmt.Errorf("db: chain event put %s: %w", id, mapBusy(err))
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("db: chain event put %s: rows affected: %w", id, mapBusy(err))
	}
	return n > 0, nil
}

// ChainEventAppend appends one trace row for chain id under the next seq after
// the chain's current maximum.
func (t *Tx) ChainEventAppend(id string, e ChainEventRow) error {
	if _, err := t.exec(`INSERT INTO chain_event (chain_id, seq, ts, phase, step, member, round, event, action, reason, plan)
		SELECT ?, COALESCE(MAX(seq), 0) + 1, ?, ?, ?, ?, ?, ?, ?, ?, ? FROM chain_event WHERE chain_id = ?`,
		id, formatTime(e.TS), e.Phase, e.Step, e.Member, e.Round, e.Event, e.Action, e.Reason, e.Plan, id); err != nil {
		return fmt.Errorf("db: chain event append %s: %w", id, mapBusy(err))
	}
	return nil
}
