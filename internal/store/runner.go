package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/spawn"
)

// The parts of a round that run as a process of their own.
const (
	PartRound = "round"
	PartGate  = "gate"
	// PartCheck is a check a client asked a served binding for, and every check and
	// cleanup of a chain, whose rows are kept under the chain.
	PartCheck = "check"

	partConsult = "consult/"
)

// PartConsult is the part of one consult.
func PartConsult(id string) string { return partConsult + id }

// ChainCheckStarting is the result of a chain's check while its process is not
// recorded yet.
const ChainCheckStarting = "starting"

// RunnerStart is a process that is about to be started, and what will be saved once it
// is there: a binding with entries for its log, or one check of a chain.
type RunnerStart struct {
	Part  string
	Token spawn.Token
	Unit  string
	Site  string
	// Log is the file that gets the process's exit trailer, and LogSize its size now.
	Log     string
	LogSize int64
	At      time.Time

	// Binding is what the caller will save, without the process.
	Binding *Binding
	Entries []LogEntry

	Chain string
	Check *db.ChainCheckRow
}

// Runner is a start that was not settled when the state lock was taken. Whoever made
// it is gone: a start takes place under that lock.
type Runner struct {
	RunnerStart
	Round     int
	PID       int
	StartedAt int64

	key db.RunnerKey
	// was is the process the record named before the start, and base the binding then,
	// nil for a check of a chain.
	was  processRef
	base *Binding
}

// Name is the binding or the chain the start was for.
func (r Runner) Name() string {
	if r.Check != nil {
		return r.Chain
	}
	return r.Binding.Name
}

type processRef struct {
	PID       int   `json:"pid,omitempty"`
	StartedAt int64 `json:"started_at,omitempty"`
}

type runnerIntent struct {
	Binding *Binding          `json:"binding,omitempty"`
	Entries []LogEntry        `json:"entries,omitempty"`
	Chain   string            `json:"chain,omitempty"`
	Check   *db.ChainCheckRow `json:"check,omitempty"`
	LogSize int64             `json:"log_size,omitempty"`
	Was     processRef        `json:"was"`
	Base    *Binding          `json:"base,omitempty"`
}

// same reports whether two records mean one process. The start time of a process is read
// off a clock more than once, so it may differ by a second, as Alive allows too.
func (p processRef) same(q processRef) bool {
	d := p.StartedAt - q.StartedAt
	return p.PID == q.PID && -1 <= d && d <= 1
}

// processOf returns the process a binding names for a part.
func processOf(b Binding, part string) processRef {
	switch {
	case part == PartRound:
		return processRef{PID: b.Builder.PID, StartedAt: b.Builder.StartedAt}
	case part == PartGate && b.GateRun != nil:
		return processRef{PID: b.GateRun.PID, StartedAt: b.GateRun.StartedAt}
	case part == PartCheck && b.CheckRun != nil && !b.CheckRun.Settled():
		return processRef{PID: b.CheckRun.PID, StartedAt: b.CheckRun.StartedAt}
	}
	if i := consultAt(b, part); i >= 0 && b.Consults[i].Live() {
		return processRef{PID: b.Consults[i].Endpoint.PID, StartedAt: b.Consults[i].Endpoint.StartedAt}
	}
	return processRef{}
}

func consultAt(b Binding, part string) int {
	id, ok := strings.CutPrefix(part, partConsult)
	if !ok {
		return -1
	}
	for i, c := range b.Consults {
		if c.ID == id {
			return i
		}
	}
	return -1
}

// withProcess returns b naming p for a part.
func withProcess(b Binding, part string, p processRef) (Binding, error) {
	switch {
	case part == PartRound:
		b.Builder.PID, b.Builder.StartedAt = p.PID, p.StartedAt
	case part == PartGate && b.GateRun != nil:
		run := *b.GateRun
		run.PID, run.StartedAt = p.PID, p.StartedAt
		b.GateRun = &run
	case part == PartCheck && b.CheckRun != nil:
		run := *b.CheckRun
		run.PID, run.StartedAt = p.PID, p.StartedAt
		b.CheckRun = &run
	default:
		i := consultAt(b, part)
		if i < 0 {
			return b, fmt.Errorf("binding %q has no %s to record a process on", b.Name, part)
		}
		b.Consults = append([]Consult(nil), b.Consults...)
		b.Consults[i].Endpoint.PID, b.Consults[i].Endpoint.StartedAt = p.PID, p.StartedAt
	}
	return b, nil
}

// RunnerStarting records a process before it is started. It is committed when it
// returns, and the caller holds the state lock until it has saved the binding.
func (t *Tx) RunnerStarting(r RunnerStart) (Runner, error) {
	d, err := t.s.dbForWrite()
	if err != nil {
		return Runner{}, err
	}
	out := Runner{RunnerStart: r}
	intent := runnerIntent{Binding: r.Binding, Entries: r.Entries, Chain: r.Chain, Check: r.Check, LogSize: r.LogSize}
	switch {
	case r.Check != nil:
		out.key = db.RunnerKey{Binding: r.Check.ChainID, Round: r.Check.Run, Part: r.Part}
		cur, _, err := d.ChainCheckGet(r.Check.ChainID, r.Check.Run)
		if err != nil {
			return Runner{}, err
		}
		intent.Was = processRef{PID: cur.PID, StartedAt: cur.StartedAt}
	case r.Binding != nil:
		cur, err := t.s.live(d, r.Binding.Name)
		if err != nil {
			return Runner{}, err
		}
		if cur == nil {
			return Runner{}, fmt.Errorf("%s: %w", r.Binding.Name, ErrNotFound)
		}
		out.key = db.RunnerKey{Binding: cur.row.ID, Round: r.Binding.Round, Part: r.Part}
		if i := consultAt(*r.Binding, r.Part); i >= 0 {
			// A consult looks at a round that has closed.
			out.key.Round = r.Binding.Consults[i].Round
		}
		intent.Was, intent.Base = processOf(cur.b, r.Part), &cur.b
	default:
		return Runner{}, errors.New("a start with nothing to save")
	}
	out.Round = out.key.Round
	raw, err := json.Marshal(intent)
	if err != nil {
		return Runner{}, fmt.Errorf("encode the start of %q: %w", out.Name(), err)
	}
	return out, d.RunnerStart(db.Runner{
		Key: out.key, Owner: t.s.owner, Token: string(r.Token), Unit: r.Unit, Site: r.Site,
		Log: r.Log, At: r.At, Intent: string(raw),
	})
}

// RunnerRunning records the process of a start.
func (t *Tx) RunnerRunning(r Runner, pid int, startedAt int64) error {
	return t.s.withRunners(func(d *db.DB) error { return d.RunnerRunning(r.key, pid, startedAt) })
}

// RunnerGone forgets a start whose process does not run and left nothing.
func (t *Tx) RunnerGone(r Runner) error {
	return t.forget(r.key)
}

// forget removes the row of a start.
func (t *Tx) forget(k db.RunnerKey) error {
	if err := t.s.withRunners(func(d *db.DB) error { return d.RunnerDelete(k) }); err != nil {
		return err
	}
	t.holdsNothing(k)
	return nil
}

// holdsNothing ends the wait for a start under this lock too, whose settler has run.
func (t *Tx) holdsNothing(k db.RunnerKey) {
	// A copy, as callers hold pointers into the old one.
	t.unsettled = slices.DeleteFunc(slices.Clone(t.unsettled), func(r Runner) bool { return r.key == k })
}

// RunnerForget forgets the start of a part whose process the caller has stopped.
func (t *Tx) RunnerForget(name, part string, round int) error {
	d, err := t.s.dbForWrite()
	if err != nil {
		return err
	}
	id, err := t.s.liveID(d, name)
	if err != nil || id == "" {
		return err
	}
	return t.forget(db.RunnerKey{Binding: id, Round: round, Part: part})
}

// ChainCheckForget is RunnerForget for one check of a chain.
func (t *Tx) ChainCheckForget(c db.ChainRow, run int) error {
	return t.forget(db.RunnerKey{Binding: c.ID, Round: run, Part: PartCheck})
}

// RunnersRunning returns the processes the binding names, as their starts recorded them.
func (t *Tx) RunnersRunning(name string) ([]Runner, error) {
	d, err := t.s.dbForRead()
	if err != nil || d == nil {
		return nil, err
	}
	id, err := t.s.liveID(d, name)
	if err != nil || id == "" {
		return nil, err
	}
	rows, err := d.RunnersOf(id)
	if err != nil {
		return nil, err
	}
	var out []Runner
	for _, row := range rows {
		if row.Intent == "" {
			out = append(out, Runner{
				RunnerStart: RunnerStart{Part: row.Key.Part, Unit: row.Unit, Log: row.Log, At: row.At},
				Round:       row.Key.Round, PID: row.PID, StartedAt: row.StartedAt, key: row.Key,
			})
		}
	}
	return out, nil
}

func (s *Store) withRunners(fn func(*db.DB) error) error {
	d, err := s.dbForWrite()
	if err != nil {
		return err
	}
	return fn(d)
}

// RoundEndPaths returns where a round's runner leaves its report and its marker.
func (t *Tx) RoundEndPaths(name string, round int) (report, done string) {
	return t.s.ReportPath(name, round), t.s.DonePath(name, round)
}

// putChainCheck writes a check with its chain's id in it, and then brings the check's
// runner row in line, as syncRunners does for a binding.
func (t *Tx) putChainCheck(row db.ChainCheckRow) error {
	if err := t.withDB(func(dtx *db.Tx) error { return dtx.ChainCheckPut(row) }); err != nil {
		return err
	}
	named := processRef{PID: row.PID, StartedAt: row.StartedAt}
	if chainCheckEnded(row) {
		named = processRef{}
	}
	if err := t.s.withRunners(func(d *db.DB) error {
		rows, err := d.RunnersOf(row.ChainID)
		for _, r := range rows {
			if err == nil && r.Key.Round == row.Run {
				err = syncRunner(d, r, named)
			}
		}
		return err
	}); err != nil {
		slog.Warn("runner row not updated", "chain", row.ChainID, "check", row.Run, "err", err)
	}
	return nil
}

func chainCheckEnded(row db.ChainCheckRow) bool {
	return row.Result != "" && row.Result != ChainCheckStarting
}

// syncRunners brings the rows of a binding that was just saved in line with it: a
// start whose process it names is settled, and a process it no longer names has ended
// or was stopped. The save stands whatever comes of this, and a row that stays is
// settled when the lock is taken next.
func (s *Store) syncRunners(d *db.DB, id string, b Binding) {
	rows, err := d.RunnersOf(id)
	if err != nil {
		slog.Warn("runner rows not read", "binding", b.Name, "err", err)
		return
	}
	for _, row := range rows {
		if err := syncRunner(d, row, processOf(b, row.Key.Part)); err != nil {
			slog.Warn("runner row not updated", "binding", b.Name, "part", row.Key.Part, "err", err)
		}
	}
}

func syncRunner(d *db.DB, row db.Runner, named processRef) error {
	if row.Intent == "" {
		if named == (processRef{PID: row.PID, StartedAt: row.StartedAt}) {
			return nil
		}
		return d.RunnerDelete(row.Key)
	}
	if named.PID == 0 || (row.Running && named.PID != row.PID) {
		return nil
	}
	var intent runnerIntent
	if err := json.Unmarshal([]byte(row.Intent), &intent); err != nil {
		return err
	}
	if named == intent.Was {
		return nil
	}
	return d.RunnerSettled(row.Key, named.PID, named.StartedAt)
}

// SetRunnerSettler installs what WithLock calls with the starts that are not settled,
// before anything else reads a binding under the lock. fn returns those it could not
// settle.
func (s *Store) SetRunnerSettler(fn func(tx *Tx, open []Runner) []Runner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settleRunners = fn
}

// SettleRunners settles what a dead relevo left, and takes the lock only when there is
// something.
func (s *Store) SettleRunners() error {
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return err
	}
	if open, err := d.RunnersOpen(s.owner); err != nil || len(open) == 0 {
		return err
	}
	return s.WithLock(func(*Tx) error { return nil })
}

// settleOpen is WithLock's first step. A root without stores stays without them.
func (t *Tx) settleOpen() error {
	if t.s.settleRunners == nil {
		return nil
	}
	d, err := t.s.dbForRead()
	if err != nil || d == nil {
		return err
	}
	rows, err := d.RunnersOpen(t.s.owner)
	if err != nil || len(rows) == 0 {
		return err
	}
	open := make([]Runner, 0, len(rows))
	for _, row := range rows {
		r, err := runnerOf(row)
		if err != nil {
			// One bad row must not end every command. It still keeps its part from
			// being started again.
			if t.s.badRunner != row.Key {
				slog.Warn("a start cannot be settled", "err", err)
				t.s.badRunner = row.Key
			}
			continue
		}
		open = append(open, r)
	}
	t.unsettled = t.s.settleRunners(t, open)
	return nil
}

func runnerOf(row db.Runner) (Runner, error) {
	var in runnerIntent
	if err := json.Unmarshal([]byte(row.Intent), &in); err != nil {
		return Runner{}, fmt.Errorf("decode the start of %s: %w", row.Key.Binding, err)
	}
	if (in.Binding == nil) == (in.Check == nil) || (in.Binding == nil) != (in.Base == nil) {
		return Runner{}, fmt.Errorf("the start of %s names no record", row.Key.Binding)
	}
	return Runner{
		RunnerStart: RunnerStart{
			Part: row.Key.Part, Token: spawn.Token(row.Token), Unit: row.Unit, Site: row.Site, Log: row.Log,
			LogSize: in.LogSize, At: row.At, Binding: in.Binding, Entries: in.Entries, Chain: in.Chain, Check: in.Check,
		},
		Round: row.Key.Round, PID: row.PID, StartedAt: row.StartedAt,
		key: row.Key, was: in.Was, base: in.Base,
	}, nil
}

// Unsettled returns a start of the binding that nobody can say the end of, nil when there
// is none. A chain's check is not one, though a chain may have the name of its builder.
func (t *Tx) Unsettled(name string) *Runner {
	return t.unsettledStart(func(r Runner) bool { return r.Check == nil && r.Binding.Name == name })
}

// UnsettledCheck is Unsettled for the checks and cleanups of a chain.
func (t *Tx) UnsettledCheck(c db.ChainRow) *Runner {
	return t.unsettledStart(func(r Runner) bool { return r.Check != nil && r.key.Binding == c.ID })
}

func (t *Tx) unsettledStart(match func(Runner) bool) *Runner {
	if i := slices.IndexFunc(t.unsettled, match); i >= 0 {
		return &t.unsettled[i]
	}
	return nil
}
