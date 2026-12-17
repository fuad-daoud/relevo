package relevo

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/mastermind"
	"github.com/fuad-daoud/relevo/internal/store"
)

// toldWorld is a machine whose daemon is ticked by hand, and what its list of changes
// says of it.
type toldWorld struct {
	rt     Runtime
	fr     *fakeRunner
	db     *db.DB
	daemon *Daemon
	minds  *mastermind.DBRegistry
	now    time.Time
	seen   int
}

func newToldWorld(t *testing.T) *toldWorld {
	t.Helper()
	return toldWorldOf(t, newTestRuntime(t, &fakeGit{headCommitID: "head1"}))
}

func toldWorldOf(t *testing.T, rt Runtime) *toldWorld {
	t.Helper()
	w := reopenedWorld(t, rt)
	if _, err := w.minds.Create(mastermind.Record{ID: testMasterMindID, Name: testMasterMindName, HarnessKind: "claude", SessionID: "sess", CWD: "/repo"}); err != nil {
		t.Fatalf("create the mastermind: %v", err)
	}
	// The machine is told of before any work is, and with a round behind it so is the
	// project.
	if _, err := Bind(context.Background(), w.rt, BindOptions{Name: "earlier", Candidate: testClaudeRef, MasterMindID: testMasterMindName, CWD: "/repo", NoGate: true}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if _, err := Done(context.Background(), w.rt, "earlier"); err != nil {
		t.Fatalf("Done: %v", err)
	}
	w.seen = len(dbtest.Entries(t, w.db))
	return w
}

// reopenedWorld is the world as the store of rt has it.
func reopenedWorld(t *testing.T, rt Runtime) *toldWorld {
	t.Helper()
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatalf("store db: %v", err)
	}
	// The fake runner's processes start at about this time, and a check that started long
	// ago would have timed out.
	w := &toldWorld{db: d, now: time.Unix(1_700_004_000, 0).UTC()}
	now := func() time.Time { return w.now }
	w.minds = &mastermind.DBRegistry{KV: db.TxKV{DB: d}, Now: now}
	rt.DB, rt.History, rt.Gates, rt.Now, rt.MasterMinds = d, d, availability.MachineGates(d), now, w.minds
	if fr, ok := rt.Runner.(*fakeRunner); ok {
		w.fr = fr
	}
	w.rt, w.daemon = rt, NewDaemon(rt, time.Second)
	return w
}

func (w *toldWorld) ticks(t *testing.T, n int) {
	t.Helper()
	for range n {
		w.now = w.now.Add(3 * time.Second)
		if err := w.daemon.Tick(context.Background()); err != nil {
			t.Fatalf("Tick: %v", err)
		}
	}
}

// want checks what the list gained since it was last looked at, one line an entry.
func (w *toldWorld) want(t *testing.T, after string, want ...string) {
	t.Helper()
	var got []string
	for _, e := range dbtest.Entries(t, w.db)[w.seen:] {
		got = append(got, toldLine(t, w.db, e))
	}
	w.seen += len(got)
	if !slices.Equal(got, want) {
		t.Errorf("%s made the entries\n  %s\nwant\n  %s", after, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// lastNotes are the notes of the events of some kinds in the newest entry.
func (w *toldWorld) lastNotes(t *testing.T, kinds ...store.Kind) []string {
	t.Helper()
	all := dbtest.Entries(t, w.db)
	var v entry.Round
	if err := json.Unmarshal(all[len(all)-1].Value, &v); err != nil {
		t.Fatal(err)
	}
	var notes []string
	for _, e := range v.Events {
		var line store.LogEntry
		if err := json.Unmarshal([]byte(e.Entry), &line); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(kinds, line.Kind) {
			notes = append(notes, line.Note)
		}
	}
	return notes
}

// toldLine names an entry by its kind, what it is of and what became of that.
func toldLine(t *testing.T, d *db.DB, e entry.Entry) string {
	t.Helper()
	var v struct {
		Name, Status, Phase, Removed string
		State                        any
	}
	if e.Kind != entry.KindSetting {
		if err := json.Unmarshal(e.Value, &v); err != nil {
			t.Fatalf("entry %d: %v", e.Number, err)
		}
	}
	words := []string{string(e.Kind)}
	switch e.Kind {
	case entry.KindBinding:
		words = append(words, v.Name, fmt.Sprint(v.State))
	case entry.KindChain:
		words = append(words, v.Name, v.Status)
	case entry.KindRound:
		id, n, _ := strings.Cut(e.Key, "/")
		b, ok, err := d.BindingByID(id)
		if err != nil || !ok {
			t.Fatalf("binding of entry %d: %v, %v", e.Number, ok, err)
		}
		words = append(words, b.Name, n, v.Phase)
	case entry.KindSetting, entry.KindLimit:
		words = append(words, e.Key)
	}
	if v.Removed != "" {
		words = append(words, "removed")
	}
	return strings.Join(words, " ")
}

// closeRound does what the runner of name's open round does at its end, its last line of
// output aside.
func (w *toldWorld) closeRound(t *testing.T, name, report string) {
	t.Helper()
	b, err := w.rt.Store.Load(name)
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	if err := os.WriteFile(w.rt.Store.ReportPath(name, b.Round), []byte(report), 0o644); err != nil {
		t.Fatal(err)
	}
	done := w.rt.Store.DonePath(name, b.Round)
	touch(t, done)
	if err := os.Chtimes(done, w.now, w.now); err != nil {
		t.Fatal(err)
	}
}

// exit ends the runner's process as its supervisor records it.
func (w *toldWorld) exit(t *testing.T, pid int, stream string) {
	t.Helper()
	f, err := os.OpenFile(stream, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(f, "{\"type\":\"result\",\"result\":\"ok\"}\nrelevo-exit:0\n")
	if cerr := f.Close(); err != nil || cerr != nil {
		t.Fatalf("write the trailer: %v, %v", err, cerr)
	}
	w.fr.script(pid, false)
	w.fr.exit(pid, 0)
}

func (w *toldWorld) bindAndSend(t *testing.T, gate string) store.Binding {
	t.Helper()
	ctx := context.Background()
	if _, err := Bind(ctx, w.rt, BindOptions{Name: "webshop", Candidate: testClaudeRef, MasterMindID: testMasterMindName, CWD: "/repo", Gate: gate, NoGate: gate == ""}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if _, err := Send(ctx, w.rt, "webshop", writePlan(t, "do it"), SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	b, err := w.rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return b
}

// checked ends webshop's open round: its runner leaves a report and its marker, and the
// check runs and passes. A runner that lingers writes on after that.
func (w *toldWorld) checked(t *testing.T, b store.Binding, lingers bool) {
	t.Helper()
	w.closeRound(t, "webshop", "it is done")
	if !lingers {
		w.exit(t, b.Builder.PID, w.rt.Store.StreamPath("webshop", b.Round))
	}
	w.now = w.now.Add(markerRusageGrace)
	w.ticks(t, 2)
	w.want(t, "the start of the check")
	gate := w.fr.handles[len(w.fr.handles)-1].PID
	if gate == b.Builder.PID {
		t.Fatal("no check was started")
	}
	w.ticks(t, 10)
	w.want(t, "the run of the check")
	w.exit(t, gate, w.rt.Store.GateLogPath("webshop", b.Round))
	w.ticks(t, 5)
}

// TestARoundMakesExactlyTheseEntries pins how much a round adds to the list that every
// machine keeps for ever: its beginning, its end, what settled after that, and nothing for
// all that happens on the way or for who looks at it.
func TestARoundMakesExactlyTheseEntries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newToldWorld(t)

	b := w.bindAndSend(t, "make check")
	w.want(t, "a send", "binding webshop active", "round webshop 1 started")

	w.ticks(t, 30)
	for range 2 {
		if _, err := Status(ctx, w.rt); err != nil {
			t.Fatalf("Status: %v", err)
		}
	}
	w.want(t, "30 ticks and two status calls")

	w.checked(t, b, true)
	w.want(t, "the end of the check", "round webshop 1 finished")
	w.exit(t, b.Builder.PID, w.rt.Store.StreamPath("webshop", 1))
	w.ticks(t, 5)
	w.want(t, "the end of the runner's output", "round webshop 1 later")

	_, res, err := Wait(ctx, w.rt, WaitOptions{Names: []string{"webshop"}, Round: 1, Timeout: time.Second, Interval: time.Millisecond})
	if err != nil || res.Payload == "" {
		t.Fatalf("Wait = %+v, %v, want the report", res, err)
	}
	if err := w.rt.Store.MarkViewed("webshop", w.now); err != nil {
		t.Fatalf("MarkViewed: %v", err)
	}
	w.ticks(t, 30)
	w.want(t, "a delivery and a look at the report")

	if _, err := Done(ctx, w.rt, "webshop"); err != nil {
		t.Fatalf("Done: %v", err)
	}
	w.ticks(t, 30)
	w.want(t, "done", "binding webshop done")
}

// TestARoundWithNothingLateIsToldOnce: a runner that ended before its round did leaves
// nothing to tell of later, and the one entry names every file.
func TestARoundWithNothingLateIsToldOnce(t *testing.T) {
	t.Parallel()
	w := newToldWorld(t)
	b := w.bindAndSend(t, "make check")
	w.want(t, "a send", "binding webshop active", "round webshop 1 started")
	w.checked(t, b, false)
	w.ticks(t, 30)
	w.want(t, "the end of the round", "round webshop 1 finished")
}

// TestDoneOnAnOpenRoundIsToldWithItsStop: what ends the round is in the same save as its
// end, or the others would hear of a finished round that does not say why.
func TestDoneOnAnOpenRoundIsToldWithItsStop(t *testing.T) {
	t.Parallel()
	w := newToldWorld(t)
	w.bindAndSend(t, "")
	w.want(t, "a send", "binding webshop active", "round webshop 1 started")
	if _, err := Done(context.Background(), w.rt, "webshop"); err != nil {
		t.Fatalf("Done: %v", err)
	}
	if got := w.lastNotes(t, store.KindStop); !slices.Equal(got, []string{"stopped/done"}) {
		t.Errorf("the entry of the end tells of the stops %q, want stopped/done", got)
	}
	w.want(t, "done", "binding webshop done", "round webshop 1 finished")
}

// TestWhatARoundThatDoesNotEndWellMakes is the same for a round that waits for its owner
// and for one that is stopped.
func TestWhatARoundThatDoesNotEndWellMakes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("halted", func(t *testing.T) {
		t.Parallel()
		w := newToldWorld(t)
		b := w.bindAndSend(t, "")
		w.want(t, "a send", "binding webshop active", "round webshop 1 started")
		w.exit(t, b.Builder.PID, w.rt.Store.StreamPath("webshop", 1))
		w.ticks(t, 30)
		w.want(t, "a round past its time", "round webshop 1 needs_owner")
		if _, err := Send(ctx, w.rt, "webshop", writePlan(t, "go on"), SendOptions{}); err != nil {
			t.Fatalf("Send: %v", err)
		}
		w.ticks(t, 30)
		w.want(t, "the owner's answer")

		b, err := w.rt.Store.Load("webshop")
		if err != nil || b.State != store.StateActive {
			t.Fatalf("state = %s, %v, want the round to run again", b.State, err)
		}
		w.exit(t, b.Builder.PID, w.rt.Store.StreamPath("webshop", 1))
		w.ticks(t, 30)
		w.want(t, "the same trouble again", "round webshop 1 needs_owner")
	})

	t.Run("stopped", func(t *testing.T) {
		t.Parallel()
		w := newToldWorld(t)
		b := w.bindAndSend(t, "")
		w.want(t, "a send", "binding webshop active", "round webshop 1 started")
		if _, err := Stop(ctx, w.rt, "webshop", StopOptions{}); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		w.exit(t, b.Builder.PID, w.rt.Store.StreamPath("webshop", 1))
		w.ticks(t, 30)
		w.want(t, "a stop", "round webshop 1 finished", "round webshop 1 later")
	})
}

func TestARelabelMakesOneEntry(t *testing.T) {
	t.Parallel()
	w := newToldWorld(t)
	w.bindAndSend(t, "")
	w.want(t, "a send", "binding webshop active", "round webshop 1 started")
	for range 2 {
		if _, err := Bind(context.Background(), w.rt, BindOptions{Name: "webshop", MasterMindID: testMasterMindName, CWD: "/repo", Resume: true, Feature: "shops"}); err != nil {
			t.Fatalf("Bind --resume: %v", err)
		}
	}
	w.want(t, "the same label given twice", "binding webshop active")
}

// TestAConsultThatEndsAfterItsRoundIsToldWithIt: what a reviewer finds belongs to the
// round it looked at, and is told of once it is there.
func TestAConsultThatEndsAfterItsRoundIsToldWithIt(t *testing.T) {
	t.Parallel()
	w := newToldWorld(t)
	b := w.bindAndSend(t, "")
	w.want(t, "a send", "binding webshop active", "round webshop 1 started")
	b.RoundVerify = true
	if err := w.rt.Store.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	w.closeRound(t, "webshop", "it is done")
	w.exit(t, b.Builder.PID, w.rt.Store.StreamPath("webshop", 1))
	w.ticks(t, 30)
	w.want(t, "the end of the round", "round webshop 1 finished")

	b, err := w.rt.Store.Load("webshop")
	if err != nil || len(b.Consults) != 1 || b.Consults[0].State != store.ConsultRunning {
		t.Fatalf("consults = %+v, %v, want one that runs", b.Consults, err)
	}
	c := b.Consults[0].Endpoint
	w.exit(t, c.PID, c.LogPath)
	w.ticks(t, 30)
	w.want(t, "the end of the review", "round webshop 1 later")
}

// TestAServedRoundMakesNoEntry: the machine that a round is done for tells of it.
func TestAServedRoundMakesNoEntry(t *testing.T) {
	t.Parallel()
	w := newToldWorld(t)
	w.rt.Store = store.NewShared(t.TempDir(), "client1", w.db)
	w.daemon = NewDaemon(w.rt, time.Second)
	b := store.Binding{
		Name: "theirs", Owner: "client1", CWD: "/served", State: store.StateActive, Round: 1, RoundCap: 20,
		Builder: store.Endpoint{Kind: "claude", Mode: store.ModeHeadless}, BuilderCandidate: testClaudeRef,
	}
	if err := w.rt.Store.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if _, err := Send(context.Background(), w.rt, "theirs", writePlan(t, "do it"), SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	b, err := w.rt.Store.Load("theirs")
	if err != nil || b.Builder.PID == 0 {
		t.Fatalf("the round does not run: %+v, %v", b.Builder, err)
	}
	w.closeRound(t, "theirs", "it is done")
	w.exit(t, b.Builder.PID, w.rt.Store.StreamPath("theirs", 1))
	w.ticks(t, 30)
	if b, err = w.rt.Store.Load("theirs"); err != nil || b.Round != 2 {
		t.Fatalf("round = %d, %v, want the first one closed", b.Round, err)
	}
	w.want(t, "a round of a client")
}

// TestAChainOfTwoPlansMakesExactlyTheseEntries: a chain adds its beginning and its end to
// what its rounds do.
func TestAChainOfTwoPlansMakesExactlyTheseEntries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rt, _ := chainRuntime(t)
	w := toldWorldOf(t, rt)
	def := flowDefinition(t, strings.Replace(flowReviewWorkflow, `"verdict=pass": "done"`, `"verdict=pass": "plans"`, 1))
	def.Name = "default"
	opts := startedChainOptions(t, ChainOptions{Plans: []string{writePlan(t, "build it"), writePlan(t, "and this")}, Params: map[string]string{}})
	if _, err := chainStartDefinition(ctx, w.rt, opts, def); err != nil {
		t.Fatalf("chainStartDefinition: %v", err)
	}
	w.want(t, "the start", "project", "binding shop active", "binding shop-assistant active", "chain shop running", "round shop 1 started")
	next := []string{"round shop 2 started"}
	for round := 1; round <= 2; round++ {
		b := chainBinding(t, w.rt, "shop")
		w.closeRound(t, "shop", chainDoneBody())
		w.exit(t, b.Builder.PID, w.rt.Store.StreamPath("shop", b.Round))
		w.ticks(t, 5)
		n := strconv.Itoa(round)
		w.want(t, "the build", "round shop "+n+" finished", "round shop-assistant "+n+" started")
		b = chainBinding(t, w.rt, "shop-assistant")
		leaveOutput(t, w.rt, b, chainVerdictBody("pass"))
		w.exit(t, b.Builder.PID, w.rt.Store.StreamPath("shop-assistant", b.Round))
		w.ticks(t, 5)
		w.want(t, "the review", append([]string{"round shop-assistant " + n + " finished"}, next...)...)
		// The last word of the chain goes into the log of the round it ended with.
		next = []string{"chain shop done", "round shop 2 later"}
	}
	if c := flowChainRow(t, w.rt); c.Status != "done" {
		t.Errorf("status = %s (%s), want done", c.Status, c.Reason)
	}
}

func leaveOutput(t *testing.T, rt Runtime, b store.Binding, body string) {
	t.Helper()
	path := rt.Store.OutputPath(b.Name, b.Round, b.WriterRole(), readerOutputLabel(rt, b))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}
