package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Query builds one SELECT over round from the non-zero Filter fields, every value
// parameterised.
func (d *DB) Query(f Filter) ([]RoundRow, error) {
	if f.Here != "" {
		return nil, fmt.Errorf("db: query: Here must be resolved: %w", ErrInvalid)
	}

	where, args := roundFilter(f)
	query := `SELECT binding_id, binding_name, ` + roundRepo + `, feature, ticket, number, started_at, closed_at, outcome,
			candidate, account, harness, provider, model, actor, commits, tree, gate_result, cost_usd, cost_basis,
			in_tokens, cache_tokens, write_tokens, out_tokens, report_outcome, mode, server,
			(SELECT ` + archivedAt + ` FROM binding WHERE binding.id = round.binding_id), switches
		FROM round` + where
	if f.Newest {
		query += ` ORDER BY started_at DESC`
	} else {
		query += ` ORDER BY started_at ASC`
	}
	if f.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, f.Limit)
	}

	rows, err := d.sqlDB.QueryContext(context.Background(), query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: query: %w", err)
	}
	out, err := collectRows(rows, scanRoundRow)
	if err != nil {
		return nil, fmt.Errorf("db: query: %w", err)
	}
	return out, nil
}

// roundRepo is the repository a round is shown under: its project's URL, or for a
// project that has none the directory it has on this machine.
const roundRepo = `COALESCE(project_url, (SELECT common_dir FROM project_dir WHERE project_id = round.project))`

// ofBinding is a condition on the binding of a round.
func ofBinding(condition string) string {
	return `binding_id IN (SELECT id FROM binding WHERE ` + condition + `)`
}

// roundFilter turns the round-scoped Filter fields into a WHERE clause.
func roundFilter(f Filter) (string, []any) {
	var where []string
	var args []any
	add := func(clause string, vals ...any) {
		where = append(where, clause)
		args = append(args, vals...)
	}

	if f.Repo != "" {
		add(`(project_url = ? OR project IN (SELECT project_id FROM project_dir WHERE common_dir = ?))`, f.Repo, f.Repo)
	}
	if f.Feature != "" {
		add(`feature = ?`, f.Feature)
	}
	ticketFilter(f, add)
	if f.Binding != "" {
		add(`binding_name = ?`, f.Binding)
	}
	if f.MasterMind != "" {
		add(`mastermind_id IN (SELECT id FROM session WHERE session_id = ?)`, f.MasterMind)
	}
	if f.Harness != "" {
		add(`harness = ?`, f.Harness)
	}
	if f.Provider != "" {
		add(`provider = ?`, f.Provider)
	}
	if f.Model != "" {
		add(`model = ?`, f.Model)
	}
	if f.Candidate != "" {
		add(`candidate = ?`, f.Candidate)
	}
	if f.Outcome != "" {
		add(`outcome = ?`, f.Outcome)
	}
	if f.ReportOutcome != "" {
		add(`report_outcome = ?`, f.ReportOutcome)
	}
	if f.GateResult != "" {
		add(`gate_result = ?`, f.GateResult)
	}
	if f.CostBasis != "" {
		add(`cost_basis = ?`, f.CostBasis)
	}
	if f.State != "" {
		add(ofBinding(`state = ?`), f.State)
	}
	if f.Round != 0 {
		add(`number = ?`, f.Round)
	}
	if !f.Since.IsZero() {
		add(`started_at >= ?`, formatTime(f.Since))
	}
	if !f.Until.IsZero() {
		add(`started_at < ?`, formatTime(f.Until))
	}
	if f.Archived != nil {
		if *f.Archived {
			add(ofBinding(`(` + archivedAt + `) IS NOT NULL`))
		} else {
			add(ofBinding(`(` + archivedAt + `) IS NULL`))
		}
	}

	if len(where) == 0 {
		return "", nil
	}
	return ` WHERE ` + strings.Join(where, " AND "), args
}

// ticketMatch builds the WHERE clause for Filter.Ticket. A bare N or #N
// matches any stored ticket ending in #N -- the number is digits only, so the
// LIKE pattern takes no wildcard from the value; every other stored form (a
// project path, an issue key, an opaque URL) matches the stored form exactly,
// and a value no stored ticket equals matches nothing.
func ticketMatch(value string) (string, any) {
	if n, ok := bareTicketNumber(value); ok {
		return `ticket LIKE '%#' || ?`, n
	}
	return `ticket = ?`, value
}

// bareTicketNumber returns the digits of a bare "N" or "#N" ticket value.
func bareTicketNumber(s string) (string, bool) {
	n := strings.TrimPrefix(s, "#")
	if n == "" {
		return "", false
	}
	for i := 0; i < len(n); i++ {
		if n[i] < '0' || n[i] > '9' {
			return "", false
		}
	}
	return n, true
}

func ticketFilter(f Filter, add func(string, ...any)) {
	if f.Ticket == "" {
		return
	}
	clause, arg := ticketMatch(f.Ticket)
	add(clause, arg)
}

func scanRoundRow(s rowScanner) (RoundRow, error) {
	var row RoundRow
	if err := s.Scan(&row.BindingID, &row.BindingName, &row.Repo, &row.Feature, &row.Ticket,
		&row.Number, textTime{&row.StartedAt}, textTimePtr{&row.ClosedAt}, &row.Outcome,
		&row.Candidate, &row.Account, &row.Harness, &row.Provider, &row.Model, orEmpty{&row.Actor},
		&row.Commits, &row.Tree, &row.GateResult, &row.CostUSD, &row.CostBasis,
		&row.InTokens, &row.CacheTokens, &row.WriteTokens, &row.OutTokens,
		&row.ReportOutcome, &row.Mode, &row.Server,
		textTimePtr{&row.ArchivedAt}, &row.Switches); err != nil {
		return RoundRow{}, err
	}
	row.Archived = row.ArchivedAt != nil
	if row.ClosedAt != nil {
		ms := row.ClosedAt.Sub(row.StartedAt).Milliseconds()
		row.DurationMS = &ms
	}
	return row, nil
}

const bindingRowCols = bindingCols + `, ` + archivedAt + `,
	(SELECT COUNT(*) FROM round WHERE binding_id = binding.id),
	COALESCE((SELECT MAX(started_at) FROM round WHERE binding_id = binding.id), created_at) AS last_activity`

func scanBindingRow(s rowScanner) (BindingRow, error) {
	var br BindingRow
	var err error
	br.Binding, err = scanBindingWith(s, textTimePtr{&br.ArchivedAt}, &br.Rounds, textTime{&br.LastActivity})
	return br, err
}

// Bindings lists every binding, removed ones included, newest activity first.
func (d *DB) Bindings() ([]BindingRow, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(),
		`SELECT `+bindingRowCols+` FROM binding ORDER BY last_activity DESC`)
	if err != nil {
		return nil, fmt.Errorf("db: bindings: %w", mapBusy(err))
	}
	out, err := collectRows(rows, scanBindingRow)
	if err != nil {
		return nil, fmt.Errorf("db: bindings: %w", mapBusy(err))
	}
	return out, nil
}

// Binding returns the newest binding that has or had this name, whoever writes it.
func (d *DB) Binding(name string) (BindingRow, bool, error) {
	br, err := scanBindingRow(d.sqlDB.QueryRowContext(context.Background(),
		`SELECT `+bindingRowCols+` FROM binding WHERE name = ? ORDER BY created_at DESC LIMIT 1`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return BindingRow{}, false, nil
	}
	if err != nil {
		return BindingRow{}, false, fmt.Errorf("db: binding: %w", mapBusy(err))
	}
	return br, true, nil
}
