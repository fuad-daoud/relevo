package relevo

// Per-round write ceiling: a running round rewrites the binding's
// stream cursor, its progress clocks and a served poll's live copy on every
// tick. None of those is a fact of the binding, so none may write a row of the shared
// database; only transitions may. The counts below are enumerations, not
// guesses: each row names the transition that writes it, and any row beyond
// them is the per-tick rewrite the machine-local overlay exists to stop.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/store"
)

const (
	// The round's binding rows, counted from the window's opening:
	// start (the save that opens round 1), close (the save that files the
	// report entry), deliver (the save that settles the binding done).
	// A tick moves only overlay fields and writes no shared row at all.
	ceilingRoundBindingRecords = 3
	// The session rows the round may write: the binding names a session the history
	// already has, so no save notes it again.
	ceilingRoundMastermindRows = 0

	ceilingTicks         = 20 // ticks the loop drives per round
	ceilingStreamLines   = 20 // lines appended per tick when streaming (400 in all)
	ceilingQuietLines    = 0  // the control round streams nothing
	ceilingBinding       = "webshop"
	ceilingMasterMindID  = "pl_ceiling"
	ceilingMasterSession = "sess-ceiling"

	// A claude stream line that names no session: the drain advances the
	// cursor past it without recording a session id, which is a field of the record.
	ceilingStreamLine = `{"type":"assistant","message":{"content":[{"type":"text","text":"ceiling tick line"}]}}` + "\n"
)

// ceilingWorld is one round's counted world. seenBR/seenMM are the counted rows so far,
// so every assertion below is about the rows a moment of the round newly wrote.
type ceilingWorld struct {
	t      *testing.T
	ctx    context.Context
	rt     Runtime
	s      *store.Store
	writes *dbtest.Writes
	seenBR int
	seenMM int
	// seenHistory counts the rows of what a binding leaves behind: rounds, events, files.
	seenHistory int
}

// TestRunningRoundWritesNoRecordPerTick is the deterministic core of the
// write ceiling: one whole round -- open, a streaming tick loop, close,
// deliver -- driven through the real drain and progress helpers.
// Every tick must write no row of the shared database, the round must write only its transition rows, and the same round
// streamed with hundreds of lines across the same ticks must write exactly
// what the quiet round writes.
func TestRunningRoundWritesNoRecordPerTick(t *testing.T) {
	quiet := runRoundWriteCeiling(t, ceilingQuietLines)
	streamed := runRoundWriteCeiling(t, ceilingStreamLines)

	if streamed.bindingRecords != quiet.bindingRecords || streamed.mastermindRows != quiet.mastermindRows {
		t.Errorf("round streaming %d lines across %d ticks wrote %d binding and %d session rows, "+
			"same round streaming %d lines wrote %d and %d: stream volume must not be a variable in the write count",
			ceilingStreamLines*ceilingTicks, ceilingTicks, streamed.bindingRecords, streamed.mastermindRows,
			ceilingQuietLines, quiet.bindingRecords, quiet.mastermindRows)
	}
	if quiet.bindingRecords != ceilingRoundBindingRecords {
		t.Errorf("the round wrote %d binding rows, want the pinned %d (start, close, deliver): "+
			"any row beyond the transitions is a per-tick shared-row rewrite",
			quiet.bindingRecords, ceilingRoundBindingRecords)
	}
	if quiet.mastermindRows != ceilingRoundMastermindRows {
		t.Errorf("the round wrote %d session rows, want the pinned %d: a save is not a new sighting",
			quiet.mastermindRows, ceilingRoundMastermindRows)
	}
}

// roundWriteCount is the rows one whole round writes, per counted table.
type roundWriteCount struct {
	bindingRecords int
	mastermindRows int
}

func runRoundWriteCeiling(t *testing.T, linesPerTick int) roundWriteCount {
	t.Helper()
	c := &ceilingWorld{t: t, ctx: context.Background(), rt: newRuntime(t)}
	c.s = c.rt.Store
	d, err := c.s.DB()
	if err != nil {
		t.Fatalf("store DB: %v", err)
	}

	// Everything outside the counted window happens before the recorder starts: the
	// binding is added, and its session with it.
	if err := c.s.Save(ceilingBound()); err != nil {
		t.Fatalf("seed binding: %v", err)
	}
	if _, ok, err := d.SessionBySession("claude", ceilingMasterSession); err != nil || !ok {
		t.Fatalf("the binding's session is not noted: %v, %v", ok, err)
	}
	c.writes = dbtest.CountWrites(t, c.s.StoresDir())

	c.openRound()
	startBR, startMM := c.rows()
	if startBR != 1 || startMM != 0 {
		c.t.Errorf("opening the round wrote %d binding and %d session rows, want the one transition write and no mastermind row", startBR, startMM)
	}
	c.seenBR, c.seenMM, c.seenHistory = startBR, startMM, c.history()
	for i := 1; i <= ceilingTicks; i++ {
		c.tick(i, linesPerTick)
	}
	c.closeRound()
	c.deliver()

	br, mm := c.rows()
	return roundWriteCount{bindingRecords: br, mastermindRows: mm}
}

// ceilingBound is a headless builder's binding before its first round, served
// in flavour so a RemoteLive refresh belongs on its ticks the way
// remote_sync.go writes one on every poll of a running served round.
func ceilingBound() store.Binding {
	return store.Binding{
		Name: ceilingBinding, CWD: "/repo", State: store.StateActive, RoundCap: 20,
		MasterMind:   store.Endpoint{Kind: "claude", SessionID: ceilingMasterSession},
		MasterMindID: ceilingMasterMindID,
		Builder: store.Endpoint{
			Kind: "claude", Mode: store.ModeHeadless, Server: "http://served.invalid",
		},
	}
}

// openRound is the send transition: round 1 opens with its prompt entry, and
// the first progress observation is folded into the same save because a fresh
// observation carries a field of the record (the clock's home object) the first time.
func (c *ceilingWorld) openRound() {
	c.t.Helper()
	b, err := c.s.Load(ceilingBinding)
	if err != nil {
		c.t.Fatalf("load for start: %v", err)
	}
	b.Round = 1
	b.RoundStartedAt = baseTime
	b.Builder.StreamRound = 1
	b.Builder.StreamStart = 0
	b.Progress = &store.Progress{SampledAt: baseTime, TreeAt: baseTime, OutputAt: baseTime}
	if err := c.s.Save(b); err != nil {
		c.t.Fatalf("start round: %v", err)
	}
}

// tick drives one running-round tick through the real helpers: the drain
// advances the cursor over any new stream lines, progressStep samples the
// clocks at a fresh instant past the interval, and the served live copy is
// refreshed; the whole save goes through the store's own write path.
func (c *ceilingWorld) tick(i, linesPerTick int) {
	c.t.Helper()
	if linesPerTick > 0 {
		streamWrite(c.t, c.rt, strings.Repeat(ceilingStreamLine, linesPerTick))
	}
	b, err := c.s.Load(ceilingBinding)
	if err != nil {
		c.t.Fatalf("load for tick %d: %v", i, err)
	}
	b = drainStream(c.rt, b)
	now := baseTime.Add(time.Duration(i) * 31 * time.Second)
	b = progressStep(c.rt, b, now, sampleSignals(c.ctx, c.rt, b))
	b.Builder.RemoteLive = &store.LiveFacts{
		At: now, PID: 4711, Tail: []string{"served poll", strings.Repeat("x", i)},
	}
	if err := c.s.Save(b); err != nil {
		c.t.Fatalf("save tick %d: %v", i, err)
	}

	br, mm := c.rows()
	if br-c.seenBR != 0 || mm-c.seenMM != 0 {
		c.t.Errorf("tick %d wrote %d binding and %d session rows, want 0 and 0: "+
			"a tick moves the cursor, the clocks and the served live copy, none of which is a fact of the binding",
			i, br-c.seenBR, mm-c.seenMM)
	}
	if got := c.history(); got != c.seenHistory {
		c.t.Errorf("tick %d wrote %d rows of the history, want none", i, got-c.seenHistory)
	}
	c.seenBR, c.seenMM = br, mm
}

// closeRound is the marker close as the store sees it: the round's report
// entry is filed in the same transaction as the binding's save.
func (c *ceilingWorld) closeRound() {
	c.t.Helper()
	err := c.s.WithLock(func(tx *store.Tx) error {
		b, err := tx.Load(ceilingBinding)
		if err != nil {
			return err
		}
		return tx.SaveWithLog(b, store.LogEntry{
			TS: baseTime.Add(time.Duration(ceilingTicks) * 31 * time.Second), Round: 1,
			Direction: store.DirToMasterMind, Kind: store.KindReport,
			Path: c.s.ReportPath(ceilingBinding, 1),
		})
	})
	if err != nil {
		c.t.Fatalf("close round: %v", err)
	}
}

// deliver is the round's delivery transition: the report is taken and the
// binding settles done.
func (c *ceilingWorld) deliver() {
	c.t.Helper()
	b, err := c.s.Load(ceilingBinding)
	if err != nil {
		c.t.Fatalf("load for deliver: %v", err)
	}
	b.State = store.StateDone
	if err := c.s.Save(b); err != nil {
		c.t.Fatalf("deliver: %v", err)
	}
}

// rows counts the binding and session rows written since the round opened.
func (c *ceilingWorld) rows() (int, int) {
	c.t.Helper()
	return len(c.writes.Rows(c.t, "binding")), len(c.writes.Rows(c.t, "session"))
}

func (c *ceilingWorld) history() int {
	c.t.Helper()
	return len(c.writes.Rows(c.t, "round", "event", "round_file"))
}
