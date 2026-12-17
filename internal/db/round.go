package db

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"
	"time"
)

// roundFacts are the columns a round's row computes from its binding's log, in the
// order roundValues and roundTargets give them.
var roundFacts = []string{
	"started_at", "closed_at", "outcome", "needs_owner", "candidate", "account", "harness", "provider", "model", "mode",
	"actor", "tier", "commits", "tree", "gate_result", "gate_exit", "gate_duration_ms",
	"in_tokens", "cache_tokens", "write_tokens", "out_tokens", "cost_usd", "cost_basis",
	"report_outcome", "switches", "queue_wait_ms", "start_kind", "rusage_cpu_ms", "rusage_peak_mem_bytes",
	"rusage_base_bytes", "rusage_burst_bytes", "rusage_burst_secs", "rusage_cpu_some_usec", "rusage_cpu_full_usec",
	"rusage_mem_some_usec", "rusage_mem_full_usec", "rusage_io_some_usec", "rusage_io_full_usec",
	"rusage_ev_high", "rusage_ev_max", "rusage_ev_oom_kill",
}

func roundValues(r Round) []any {
	return []any{
		formatTime(r.StartedAt), timeOrNull(r.ClosedAt), r.Outcome, r.NeedsOwner, r.Candidate, r.Account, r.Harness,
		r.Provider, r.Model, r.Mode, r.Actor, r.Tier, r.Commits, r.Tree, r.GateResult, r.GateExit, r.GateDurationMS,
		r.InTokens, r.CacheTokens, r.WriteTokens, r.OutTokens, r.CostUSD, r.CostBasis,
		r.ReportOutcome, r.Switches, r.QueueWaitMS, r.StartKind, r.RusageCPUMS, r.RusagePeakMemBytes,
		r.RusageBaseBytes, r.RusageBurstBytes, r.RusageBurstSecs, r.RusageCPUSomeUsec, r.RusageCPUFullUsec,
		r.RusageMemSomeUsec, r.RusageMemFullUsec, r.RusageIOSomeUsec, r.RusageIOFullUsec,
		r.RusageEvHigh, r.RusageEvMax, r.RusageEvOOMKill,
	}
}

// RoundColumns is what r says by the name of the column that keeps it, without the
// columns that name the round or repeat its binding's, and without owes_entry, which is
// no fact of a round.
func RoundColumns(r Round) map[string]any {
	out := make(map[string]any, len(roundFacts))
	for i, v := range roundValues(r) {
		// The columns are texts and numbers, which always convert.
		out[roundFacts[i]], _ = driver.DefaultParameterConverter.ConvertValue(v)
	}
	return out
}

func roundTargets(r *Round) []any {
	return []any{
		textTime{&r.StartedAt}, textTimePtr{&r.ClosedAt}, &r.Outcome, &r.NeedsOwner, &r.Candidate, &r.Account, &r.Harness,
		&r.Provider, &r.Model, &r.Mode, orEmpty{&r.Actor}, &r.Tier, &r.Commits, &r.Tree, &r.GateResult, &r.GateExit,
		&r.GateDurationMS, &r.InTokens, &r.CacheTokens, &r.WriteTokens, &r.OutTokens, &r.CostUSD, &r.CostBasis,
		&r.ReportOutcome, &r.Switches, &r.QueueWaitMS, &r.StartKind, &r.RusageCPUMS, &r.RusagePeakMemBytes,
		&r.RusageBaseBytes, &r.RusageBurstBytes, &r.RusageBurstSecs, &r.RusageCPUSomeUsec, &r.RusageCPUFullUsec,
		&r.RusageMemSomeUsec, &r.RusageMemFullUsec, &r.RusageIOSomeUsec, &r.RusageIOFullUsec,
		&r.RusageEvHigh, &r.RusageEvMax, &r.RusageEvOOMKill,
	}
}

// putRoundSQL makes one round's row, or changes the one there is and writes nothing
// when every column holds its value already.
//
// Two columns keep what is stored. A round whose log does not say when it began keeps
// the time its row was made. And one whose log names no account keeps the account it
// was given: an entry of an older relevo said nothing about accounts.
var putRoundSQL = func() string {
	const binding = `machine, owner, name, project, project_url, feature, ticket, mastermind_id, server`
	marks := strings.Repeat(", ?", len(roundFacts))
	began := fmt.Sprintf("?%d", 3+len(roundFacts))
	set := make([]string, 0, len(roundFacts))
	differs := make([]string, 0, len(roundFacts))
	for _, c := range roundFacts {
		next := "excluded." + c
		switch c {
		case "started_at":
			next = "CASE WHEN " + began + " THEN excluded.started_at ELSE round.started_at END"
		case "account":
			next = "COALESCE(excluded.account, round.account)"
		}
		set = append(set, c+" = "+next)
		differs = append(differs, "round."+c+" IS NOT "+next)
	}
	return `INSERT INTO round (binding_id, number, machine, owner, binding_name, project, project_url, feature, ticket,
			mastermind_id, server, ` + strings.Join(roundFacts, ", ") + `)
		SELECT ?1, ?2, ` + binding + marks + ` FROM binding WHERE id = ?1
		ON CONFLICT (binding_id, number) DO UPDATE SET ` + strings.Join(set, ", ") + `
		WHERE ` + strings.Join(differs, " OR ")
}()

func (t *Tx) putRound(bindingID string, r Round) (written bool, err error) {
	if r.Number < 1 || !ValidOutcome(r.Outcome) {
		return false, fmt.Errorf("db: round %d of %s: outcome %q: %w", r.Number, bindingID, r.Outcome, ErrInvalid)
	}
	if r.Actor == "" {
		r.Actor = "builder"
	}
	news, err := t.touchRound(bindingID, r.Number)
	if err != nil {
		return false, err
	}
	began := !r.StartedAt.IsZero()
	if !began {
		r.StartedAt = time.Now()
	}
	args := append([]any{bindingID, r.Number}, roundValues(r)...)
	res, err := t.exec(putRoundSQL, append(args, began)...)
	if err != nil {
		return false, fmt.Errorf("db: round %d of %s: %w", r.Number, bindingID, mapBusy(err))
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("db: round %d of %s: %w", r.Number, bindingID, err)
	}
	news.change(n > 0)
	return n > 0, nil
}

// RoundsOwing returns the rounds of a binding that news is owed of, in order.
func (d *DB) RoundsOwing(bindingID string) ([]int, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(),
		`SELECT number FROM round WHERE binding_id = ? AND owes_entry = 1 ORDER BY number`, bindingID)
	if err != nil {
		return nil, fmt.Errorf("db: rounds owing of %s: %w", bindingID, mapBusy(err))
	}
	out, err := collectRows(rows, scanInt)
	if err != nil {
		return nil, fmt.Errorf("db: rounds owing of %s: %w", bindingID, mapBusy(err))
	}
	return out, nil
}

func (t *Tx) round(bindingID string, n int) (Round, error) {
	r, err := scanRound(t.queryRow(`SELECT `+roundCols+` FROM round WHERE binding_id = ? AND number = ?`, bindingID, n))
	if err != nil {
		return Round{}, fmt.Errorf("db: round %d of %s: %w", n, bindingID, mapBusy(err))
	}
	return r, nil
}

var roundCols = `binding_id, number, ` + strings.Join(roundFacts, ", ")

func scanRound(s rowScanner) (Round, error) {
	var r Round
	err := s.Scan(append([]any{&r.BindingID, &r.Number}, roundTargets(&r)...)...)
	return r, err
}

// Rounds returns a binding's rounds in order.
func (d *DB) Rounds(bindingID string) ([]Round, error) {
	return listRounds(context.Background(), d.sqlDB, bindingID)
}

func (t *Tx) Rounds(bindingID string) ([]Round, error) { return listRounds(t.ctx, t.conn, bindingID) }

func listRounds(ctx context.Context, q queryer, bindingID string) ([]Round, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT `+roundCols+` FROM round WHERE binding_id = ? ORDER BY number ASC`, bindingID)
	if err != nil {
		return nil, fmt.Errorf("db: rounds: %w", mapBusy(err))
	}
	out, err := collectRows(rows, scanRound)
	if err != nil {
		return nil, fmt.Errorf("db: rounds: %w", mapBusy(err))
	}
	return out, nil
}

// RoundNumbers returns which rounds of a binding have a row, ascending.
func (t *Tx) RoundNumbers(bindingID string) ([]int, error) {
	rows, err := t.conn.QueryContext(t.ctx, `SELECT number FROM round WHERE binding_id = ? ORDER BY number ASC`, bindingID)
	if err != nil {
		return nil, fmt.Errorf("db: rounds: %w", mapBusy(err))
	}
	out, err := collectRows(rows, scanInt)
	if err != nil {
		return nil, fmt.Errorf("db: rounds: %w", mapBusy(err))
	}
	return out, nil
}
