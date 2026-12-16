package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// MasterMindBySession returns the mastermind row for one (harness_kind, session_id),
// false when there is none; `relevo mastermind init` reuses that row's id. An
// error here is not a missing mastermind, so the two outcomes are reported apart.
//
// The lookup is scoped to this handle's machine, like the (machine, harness_kind,
// session_id) index the upsert guards: on a machine database carrying more than
// one installation, a session another installation registered must not answer
// for this one.
func (d *DB) MasterMindBySession(kind, session string) (MasterMind, bool, error) {
	return mastermindBySession(context.Background(), d.sqlDB, d.machine, kind, session)
}

// MasterMindBySession is MasterMindBySession on the transaction's own machine: a
// mirror that met a binding naming an id the session no longer answers to looks
// up the row that does hold the session, on the same machine the upsert's own
// uniqueness guard covers.
func (t *Tx) MasterMindBySession(kind, session string) (MasterMind, bool, error) {
	return mastermindBySession(t.ctx, t.conn, t.machine, kind, session)
}

func mastermindBySession(ctx context.Context, q queryer, machine, kind, session string) (MasterMind, bool, error) {
	var (
		p         MasterMind
		firstSeen string
		lastSeen  string
	)
	err := q.QueryRowContext(ctx,
		`SELECT id, harness_kind, session_id, first_seen, last_seen
		   FROM mastermind WHERE `+machineScope+` AND harness_kind = ? AND session_id = ?`,
		machine, kind, session).Scan(&p.ID, &p.HarnessKind, &p.SessionID, &firstSeen, &lastSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return MasterMind{}, false, nil
	}
	if err != nil {
		return MasterMind{}, false, fmt.Errorf("db: mastermind by session: %w", err)
	}

	if p.FirstSeen, err = parseTime(firstSeen); err != nil {
		return MasterMind{}, false, fmt.Errorf("db: mastermind by session: parse first_seen: %w", err)
	}
	if p.LastSeen, err = parseTime(lastSeen); err != nil {
		return MasterMind{}, false, fmt.Errorf("db: mastermind by session: parse last_seen: %w", err)
	}
	return p, true, nil
}

const roundColumns = `id, binding_id, number, started_at, closed_at, outcome, actor,
	candidate, account, harness, provider, model, mode, tier,
	commits, tree, gate_result, gate_exit, gate_duration_ms,
	in_tokens, cache_tokens, write_tokens, out_tokens, cost_usd, cost_basis,
	report_outcome, switches,
	queue_wait_ms, start_kind, rusage_cpu_ms, rusage_peak_mem_bytes,
	rusage_base_bytes, rusage_burst_bytes, rusage_burst_secs,
	rusage_cpu_some_usec, rusage_cpu_full_usec,
	rusage_mem_some_usec, rusage_mem_full_usec,
	rusage_io_some_usec, rusage_io_full_usec,
	rusage_ev_high, rusage_ev_max, rusage_ev_oom_kill`

func scanRound(s rowScanner) (Round, error) {
	var r Round
	var startedAt string
	var closedAt sql.Null[string]
	var candidate, account, harness, provider, model, mode, tier sql.Null[string]
	var commits sql.Null[int64]
	var tree, gateResult sql.Null[string]
	var gateExit sql.Null[int64]
	var gateDurationMS sql.Null[int64]
	var inTokens, cacheTokens, writeTokens, outTokens sql.Null[int64]
	var costUSD sql.Null[float64]
	var costBasis, reportOutcome sql.Null[string]
	var queueWaitMS, rusageCPUMS, rusagePeakMemBytes sql.Null[int64]
	var measurements roundScanMeasurements
	var startKind sql.Null[string]

	if err := s.Scan(&r.ID, &r.BindingID, &r.Number, &startedAt, &closedAt, &r.Outcome, &r.Actor,
		&candidate, &account, &harness, &provider, &model, &mode, &tier,
		&commits, &tree, &gateResult, &gateExit, &gateDurationMS,
		&inTokens, &cacheTokens, &writeTokens, &outTokens, &costUSD, &costBasis,
		&reportOutcome, &r.Switches,
		&queueWaitMS, &startKind, &rusageCPUMS, &rusagePeakMemBytes,
		&measurements.base, &measurements.burst, &measurements.bsecs,
		&measurements.cpuSome, &measurements.cpuFull,
		&measurements.memSome, &measurements.memFull,
		&measurements.ioSome, &measurements.ioFull,
		&measurements.evHigh, &measurements.evMax, &measurements.evOOM); err != nil {
		return Round{}, fmt.Errorf("scan: %w", err)
	}

	st, err := parseTime(startedAt)
	if err != nil {
		return Round{}, fmt.Errorf("parse started_at: %w", err)
	}
	r.StartedAt = st
	if r.ClosedAt, err = nullTimeFrom(closedAt); err != nil {
		return Round{}, fmt.Errorf("parse closed_at: %w", err)
	}
	r.Candidate = ptrIfValid(candidate)
	r.Account = ptrIfValid(account)
	r.Harness = ptrIfValid(harness)
	r.Provider = ptrIfValid(provider)
	r.Model = ptrIfValid(model)
	r.Mode = ptrIfValid(mode)
	r.Tier = ptrIfValid(tier)
	r.Commits = intPtr(commits)
	r.Tree = ptrIfValid(tree)
	r.GateResult = ptrIfValid(gateResult)
	r.GateExit = intPtr(gateExit)
	r.GateDurationMS = ptrIfValid(gateDurationMS)
	r.InTokens = ptrIfValid(inTokens)
	r.CacheTokens = ptrIfValid(cacheTokens)
	r.WriteTokens = ptrIfValid(writeTokens)
	r.OutTokens = ptrIfValid(outTokens)
	r.CostUSD = ptrIfValid(costUSD)
	r.CostBasis = ptrIfValid(costBasis)
	r.ReportOutcome = ptrIfValid(reportOutcome)
	r.QueueWaitMS = ptrIfValid(queueWaitMS)
	r.StartKind = ptrIfValid(startKind)
	r.RusageCPUMS = ptrIfValid(rusageCPUMS)
	r.RusagePeakMemBytes = ptrIfValid(rusagePeakMemBytes)
	assignRoundMeasurements(&r, measurements)

	return r, nil
}

// roundScanMeasurements is the twelve nullable measurement columns in
// roundColumns order, scanned and assigned as one group.
type roundScanMeasurements struct {
	base, burst, bsecs   sql.Null[int64]
	cpuSome, cpuFull     sql.Null[int64]
	memSome, memFull     sql.Null[int64]
	ioSome, ioFull       sql.Null[int64]
	evHigh, evMax, evOOM sql.Null[int64]
}

// assignRoundMeasurements copies one scanned measurement group onto the row:
// a NULL stays nil, so a pre-change row reads as no measurement.
func assignRoundMeasurements(r *Round, m roundScanMeasurements) {
	r.RusageBaseBytes = ptrIfValid(m.base)
	r.RusageBurstBytes = ptrIfValid(m.burst)
	r.RusageBurstSecs = ptrIfValid(m.bsecs)
	r.RusageCPUSomeUsec = ptrIfValid(m.cpuSome)
	r.RusageCPUFullUsec = ptrIfValid(m.cpuFull)
	r.RusageMemSomeUsec = ptrIfValid(m.memSome)
	r.RusageMemFullUsec = ptrIfValid(m.memFull)
	r.RusageIOSomeUsec = ptrIfValid(m.ioSome)
	r.RusageIOFullUsec = ptrIfValid(m.ioFull)
	r.RusageEvHigh = ptrIfValid(m.evHigh)
	r.RusageEvMax = ptrIfValid(m.evMax)
	r.RusageEvOOMKill = ptrIfValid(m.evOOM)
}

func (d *DB) Rounds(bindingID string) ([]Round, error) {
	return listRounds(context.Background(), d.sqlDB, bindingID)
}

func (t *Tx) Rounds(bindingID string) ([]Round, error) { return listRounds(t.ctx, t.conn, bindingID) }

func listRounds(ctx context.Context, q queryer, bindingID string) ([]Round, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+roundColumns+` FROM round WHERE binding_id = ? ORDER BY number ASC`, bindingID)
	if err != nil {
		return nil, fmt.Errorf("db: rounds: %w", err)
	}
	out, err := collectRows(rows, scanRound)
	if err != nil {
		return nil, fmt.Errorf("db: rounds: %w", err)
	}
	return out, nil
}

// Cursor reads how far source was ingested: a byte offset and a hash of one file.
func (d *DB) Cursor(source string) (Cursor, bool, error) {
	return getCursor(context.Background(), d.sqlDB, source)
}

func (t *Tx) Cursor(source string) (Cursor, bool, error) { return getCursor(t.ctx, t.conn, source) }

func getCursor(ctx context.Context, q queryer, source string) (Cursor, bool, error) {
	var c Cursor
	var wholeSHA sql.Null[string]
	var updatedAt string
	err := q.QueryRowContext(ctx, `SELECT source, byte_offset, head_sha, whole_sha, updated_at
		FROM ingest_cursor WHERE source = ?`, source).
		Scan(&c.Source, &c.ByteOffset, &c.HeadSHA, &wholeSHA, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Cursor{}, false, nil
	}
	if err != nil {
		return Cursor{}, false, fmt.Errorf("db: cursor: %w", err)
	}
	c.WholeSHA = ptrIfValid(wholeSHA)
	ua, err := parseTime(updatedAt)
	if err != nil {
		return Cursor{}, false, fmt.Errorf("db: cursor: parse updated_at: %w", err)
	}
	c.UpdatedAt = ua
	return c, true, nil
}
