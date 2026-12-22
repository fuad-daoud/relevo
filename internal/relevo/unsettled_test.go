package relevo

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/housekeep"
	"github.com/fuad-daoud/relevo/internal/launch"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// dieStarting has a relevo die in the start of kind, on a machine where nobody can tell
// afterwards whether the process runs. The clock stands still until the test moves it.
func dieStarting(t *testing.T, kind string) (Runtime, *fakeRunner, *fakeClock) {
	t.Helper()
	rt, act := startOf(t, kind)
	fr := runnerOf(t, rt)
	clock := &fakeClock{now: rt.Now()}
	rt = withClock(rt, clock)
	fr.diesAt = fr.started + 1
	survive(func() { act(t, rt) })
	fr.findErr = spawn.ErrRunnerUnknown
	launch.SettleWith(rt.Store, fr, rt.Now)
	return rt, fr, clock
}

func startOf(t *testing.T, kind string) (Runtime, func(*testing.T, Runtime)) {
	t.Helper()
	for _, k := range startKinds() {
		if k.name == kind {
			return k.setup(t)
		}
	}
	t.Fatalf("no start kind %q", kind)
	return Runtime{}, nil
}

// TestAnUnsettledStartWaitsForAHuman: no tick and no verb may act on a binding whose
// process may be running.
func TestAnUnsettledStartWaitsForAHuman(t *testing.T) {
	t.Parallel()
	for kind, part := range map[string]string{
		"send":             "the runner of round 1",
		"a queued round":   "the runner of round 1",
		"a gate":           "the gate of round 1",
		"a served check":   "the check of round 1",
		"a verify consult": "the verify consult of round 1",
		// The record names a process of before here, which is not the one that was started.
		"a switch":                          "the runner of round 1",
		"a relaunch after a daemon restart": "the runner of round 1",
		"a gate lost to a daemon restart":   "the gate of round 1",
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			rt, fr, clock := dieStarting(t, kind)
			token := string(fr.specs[len(fr.specs)-1].Token)
			started := fr.started

			d := NewDaemon(rt, time.Second)
			for range 3 {
				if err := d.Tick(context.Background()); err != nil {
					t.Fatalf("Tick: %v", err)
				}
			}
			b := loadWebshop(t, rt)
			if b.State != store.StateNeedsYou || !strings.Contains(b.Halt, part) || !strings.Contains(b.Halt, "relevo unbind webshop") {
				t.Errorf("state %s, halt %q; want a halt that names %s", b.State, b.Halt, part)
			}
			if strings.Contains(recorded(t, rt), token) {
				t.Error("the token is in the binding or its log")
			}
			writes := dbtest.CountWrites(t, rt.Store.StoresDir())
			for range 5 {
				// Far enough apart that each tick looks for the process again.
				clock.now = clock.now.Add(40 * time.Second)
				if err := d.Tick(context.Background()); err != nil {
					t.Fatalf("Tick: %v", err)
				}
			}
			if rows := writes.Rows(t); len(rows) != 0 {
				t.Errorf("ticks that wait changed %v", rows)
			}

			if _, err := Stop(context.Background(), rt, "webshop", StopOptions{}); !errors.Is(err, ErrStartUnsettled) || strings.Contains(err.Error(), token) {
				t.Errorf("Stop = %v, want ErrStartUnsettled", err)
			}
			if _, err := Done(context.Background(), rt, "webshop"); !errors.Is(err, ErrStartUnsettled) {
				t.Errorf("Done = %v, want ErrStartUnsettled", err)
			}
			if fr.started != started || len(fr.kills) != 0 {
				t.Errorf("started %d more and killed %v", fr.started-started, fr.kills)
			}

			// It can be told again, and the start is saved over the halt.
			fr.findErr = nil
			clock.now = clock.now.Add(time.Minute)
			if err := rt.Store.SettleRunners(); err != nil {
				t.Fatal(err)
			}
			if b := loadWebshop(t, rt); b.State != store.StateActive || b.Halt != "" || len(openRunners(t, rt)) != 0 {
				t.Errorf("state %s, halt %q; want the round to go on", b.State, b.Halt)
			}
		})
	}
}

// TestUnbindEndsAnUnsettledStart: a human has looked, so the binding goes and the start
// with it.
func TestUnbindEndsAnUnsettledStart(t *testing.T) {
	t.Parallel()
	rt, fr, clock := dieStarting(t, "send")
	res, err := Unbind(context.Background(), rt, "webshop", false)
	if err != nil || !strings.Contains(res.ProcessErr, "the runner of round 1") {
		t.Fatalf("Unbind = %+v, %v; want it done, with what is not known", res, err)
	}
	// Nobody can unbind it again.
	if text := UnbindText("webshop", res); strings.Contains(text, "relevo unbind") {
		t.Errorf("UnbindText = %q, want no advice that is done already", text)
	}
	clock.now = clock.now.Add(time.Minute)
	if err := rt.Store.SettleRunners(); err != nil {
		t.Fatal(err)
	}
	if len(openRunners(t, rt)) != 0 || len(fr.kills) != 0 {
		t.Errorf("open %d, killed %v; want the start forgotten", len(openRunners(t, rt)), fr.kills)
	}
}

// TestUnbindStopsAStartThatIsSettledByIt covers an unbind that is the first command
// after the death: the process is in no binding when it begins.
func TestUnbindStopsAStartThatIsSettledByIt(t *testing.T) {
	t.Parallel()
	rt, fr, _ := dieStarting(t, "send")
	fr.findErr = nil
	res, err := Unbind(context.Background(), rt, "webshop", false)
	if err != nil || res.ProcessStopped != fr.handles[0].PID || len(fr.kills) != 1 {
		t.Errorf("Unbind = %+v, %v, killed %v; want the process stopped", res, err, fr.kills)
	}
}

// TestUnbindStopsTheRoundStartedMeanwhile has the daemon start the round again between
// the stop and the removal of the record.
func TestUnbindStopsTheRoundStartedMeanwhile(t *testing.T) {
	t.Parallel()
	for _, killFails := range []bool{false, true} {
		fr := newFakeRunner()
		rt, b := sentHeadless(t, fr)
		again, err := fr.Start(context.Background(), spawn.ProcSpec{})
		if err != nil {
			t.Fatal(err)
		}
		now := b
		now.Builder.PID, now.Builder.StartedAt = again.PID, again.StartedAt.Unix()
		if err := rt.Store.Save(now); err != nil {
			t.Fatal(err)
		}
		if killFails {
			fr.killErr = errors.New("still there")
		}
		var res UnbindResult
		if err := removeRecord(context.Background(), rt, b, true, &res); err != nil || !res.Archived {
			t.Fatalf("removeRecord = %+v, %v", res, err)
		}
		if killFails {
			if !strings.Contains(res.ProcessErr, "still there") {
				t.Errorf("ProcessErr = %q, want the failed stop", res.ProcessErr)
			}
			continue
		}
		if len(fr.kills) != 1 || fr.kills[0] != again || res.ProcessStopped != again.PID {
			t.Errorf("killed %v, result %+v; want %d alone", fr.kills, res, again.PID)
		}
	}
}

func TestUnbindNeedsToReadTheStarts(t *testing.T) {
	t.Parallel()
	rt, _, _ := dieStarting(t, "send")
	rawPrivate(t, rt, `ALTER TABLE runner RENAME TO away`)
	if _, err := Unbind(context.Background(), rt, "webshop", false); err == nil {
		t.Error("Unbind went on without knowing what runs")
	}
	if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
		t.Errorf("Tick = %v, want it to go on to the next one", err)
	}
	rawPrivate(t, rt, `ALTER TABLE away RENAME TO runner`)
	loadWebshop(t, rt)
}

func rawPrivate(t *testing.T, rt Runtime, stmt string) {
	t.Helper()
	if _, err := dbtest.RawOpen(t, db.PrivatePath(rt.Store.StoresDir())).Exec(stmt); err != nil {
		t.Fatal(err)
	}
}

// TestADoneBindingIsNotHaltedForItsStart: it was done when the start came to light, so
// nobody waits for it.
func TestADoneBindingIsNotHaltedForItsStart(t *testing.T) {
	t.Parallel()
	rt, _ := sentBinding(t)
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		b, err := tx.Load("webshop")
		if err != nil {
			return err
		}
		b.State = store.StateDone
		return haltUnsettled(context.Background(), rt, tx, b, store.Runner{})
	}); err != nil {
		t.Fatal(err)
	}
	if b := loadWebshop(t, rt); b.State != store.StateActive || b.Halt != "" {
		t.Errorf("state %s, halt %q, want nothing saved", b.State, b.Halt)
	}
}

// TestAnUnsettledChainCheckIsNeitherSettledNorDoubled has the tick wait, and a stop say
// what it does not know.
func TestAnUnsettledChainCheckIsNeitherSettledNorDoubled(t *testing.T) {
	t.Parallel()
	rt, _ := chainRuntime(t)
	fr := runnerOf(t, rt)
	clock := &fakeClock{now: rt.Now()}
	rt = withClock(rt, clock)
	startFlowChain(t, rt, cleanupFlow)
	flowAdvance(t, rt, workflow.Event{Kind: workflow.EventStepClosed, Step: "build", Member: "builder", Round: 1, Status: "done"})
	fr.diesAt = fr.started + 1
	// The cleanup's end starts the check, and the relevo dies in that.
	survive(func() { chainRedCheck(t, rt, "shop", "dirty tree\n") })
	if fr.started != fr.diesAt {
		t.Fatalf("the check was not started: %d starts, want %d", fr.started, fr.diesAt)
	}
	// The engine's state from before the death awaits the cleanup. A check that is
	// awaited and unsettled is a retry's, which is started by the tick.
	fr.findErr = spawn.ErrRunnerUnknown
	launch.SettleWith(rt.Store, fr, rt.Now)
	started := fr.started
	run := 2
	if row := loadChainCheck(t, rt, run); row.Result != chainCheckStarting {
		t.Fatalf("row = %+v, want it starting", row)
	}
	tickChainChecks(context.Background(), rt)
	if row := loadChainCheck(t, rt, run); row.Result != chainCheckStarting || fr.started != started {
		t.Errorf("after a tick: result %q and %d more starts, want neither", row.Result, fr.started-started)
	}

	c := flowChainRow(t, rt)
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		return chainKillRunningChecks(context.Background(), rt, tx, c)
	}); err != nil {
		t.Fatal(err)
	}
	if row := loadChainCheck(t, rt, run); row.Result != chainCheckStopped || !strings.Contains(row.Note, "cannot tell") {
		t.Errorf("row = %+v, want it stopped with what is not known", row)
	}
	clock.now = clock.now.Add(time.Minute)
	if err := rt.Store.SettleRunners(); err != nil {
		t.Fatal(err)
	}
	if n := len(openRunners(t, rt)); n != 0 {
		t.Errorf("%d starts stay open after the stop", n)
	}
}

// TestAGateThatCannotBeRecordedIsTriedAgain: the command did not run, so the round does
// not get an error from it.
func TestAGateThatCannotBeRecordedIsTriedAgain(t *testing.T) {
	t.Parallel()
	for _, lost := range []int{0, 9001} {
		rt, _ := gateStart(lost)(t)
		rawPrivate(t, rt, `CREATE TRIGGER refuse BEFORE INSERT ON runner BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		step := func() (b store.Binding, done bool, rec *store.GateRecord, err error) {
			_ = rt.Store.WithLock(func(tx *store.Tx) error {
				b, done, rec, err = gateStep(context.Background(), rt, tx, loadWebshopTx(t, tx))
				return nil
			})
			return b, done, rec, err
		}
		if _, done, rec, err := step(); !errors.Is(err, launch.ErrNotRecorded) || done || rec != nil {
			t.Errorf("gateStep = done %t, %+v, %v; want only the error", done, rec, err)
		}
		rawPrivate(t, rt, `DROP TRIGGER refuse`)
		if b, done, rec, err := step(); err != nil || done || rec != nil || b.GateRun == nil || b.GateRun.PID == lost {
			t.Errorf("gateStep again = %+v, done %t, %+v, %v; want the gate running", b.GateRun, done, rec, err)
		}
	}
}

func loadWebshopTx(t *testing.T, tx *store.Tx) store.Binding {
	t.Helper()
	b, err := tx.Load("webshop")
	if err != nil {
		t.Error(err)
	}
	return b
}

// TestASwitchThatCannotBeRecordedCostsNothing: no builder ran, so neither the candidate
// nor the budget of switches pays for it.
func TestASwitchThatCannotBeRecordedCostsNothing(t *testing.T) {
	t.Parallel()
	fr := newFakeRunner()
	rt, b := gateOnLimitSetup(t, fr)
	rt = at(rt, time.Minute)
	exited(fr, b, 1)
	rawPrivate(t, rt, `CREATE TRIGGER refuse BEFORE INSERT ON runner BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	tickOnce(t, rt)

	got := loadWebshop(t, rt)
	if got.State != store.StateNeedsYou || !strings.Contains(got.Halt, "never started") || got.RoundSwitches != 0 {
		t.Errorf("state %s, halt %q, %d switches; want a halt that costs no switch", got.State, got.Halt, got.RoundSwitches)
	}
	for _, g := range availability.Gates(AvailabilityDeps(rt)) {
		if g.Kind == availability.SpawnFailed {
			t.Errorf("gate = %+v, want none for a start that was not recorded", g)
		}
	}
}

// TestARolledBackStartIsForgotten: the process was stopped by the one who started it.
func TestARolledBackStartIsForgotten(t *testing.T) {
	old := sendAfterSpawn
	sendAfterSpawn = func(string) error { return errors.New("injected") }
	t.Cleanup(func() { sendAfterSpawn = old })
	for _, stays := range []bool{false, true} {
		fr := newFakeRunner()
		rt, _ := seedHeadless(t, fr)
		if stays {
			rawPrivate(t, rt, `CREATE TRIGGER refuse BEFORE DELETE ON runner BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		}
		if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "do it"), SendOptions{}); err == nil || !strings.Contains(err.Error(), "injected") {
			t.Errorf("Send = %v, want the injected failure", err)
		}
		if n := len(openRunners(t, rt)); (n != 0) != stays {
			t.Errorf("%d starts stay open, delete refused = %t", n, stays)
		}
	}

	rt, fr, c := chainCheckFixture(t)
	oldPut := chainCheckPut
	chainCheckPut = func(*store.Tx, string, db.ChainCheckRow) error { return errors.New("injected") }
	t.Cleanup(func() { chainCheckPut = oldPut })
	start := func(cleanup bool) {
		_ = rt.Store.WithLock(func(tx *store.Tx) error {
			var err error
			if cleanup {
				_, err = chainStartCleanup(context.Background(), rt, tx, c, "clean", "make clean")
			} else {
				_, err = chainStartCheck(context.Background(), rt, tx, c, "check", "make check")
			}
			if err == nil {
				t.Error("the start went through without its row")
			}
			return nil
		})
	}
	start(false)
	start(true)
	if n := len(openRunners(t, rt)); n != 0 || len(fr.kills) != 2 {
		t.Errorf("%d starts stay open, %d were killed; want both stopped and forgotten", n, len(fr.kills))
	}
	// One that could not be stopped has to stay on record.
	fr.killErr = errors.New("still there")
	start(false)
	if n := len(openRunners(t, rt)); n != 1 {
		t.Errorf("%d starts are open, want the one that runs on", n)
	}
}

func TestAServedCheckThatCannotBeRecordedIsRefused(t *testing.T) {
	t.Parallel()
	rt, _, fr := servedCheckEnv(t)
	rawPrivate(t, rt, `CREATE TRIGGER refuse BEFORE INSERT ON runner BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	_, _, err := ServedCheckStart(context.Background(), rt, "webshop", remote.CreateCheckRequest{ID: "c1", Command: "make check"})
	if !errors.Is(err, launch.ErrNotRecorded) || fr.started != 0 {
		t.Errorf("ServedCheckStart = %v with %d processes, want it refused", err, fr.started)
	}
}

// TestNothingStartsBesideAnUnsettledStart covers every verb that starts a process in the
// binding's tree, in the moment before a tick has halted it and after.
func TestNothingStartsBesideAnUnsettledStart(t *testing.T) {
	t.Parallel()
	for name, verb := range map[string]func(*testing.T, Runtime) error{
		"send": func(t *testing.T, rt Runtime) error {
			_, err := Send(context.Background(), rt, "webshop", writePlan(t, "go on"), SendOptions{})
			return err
		},
		"a chain's send": func(t *testing.T, rt Runtime) error {
			return rt.Store.WithLock(func(tx *store.Tx) error {
				_, err := guardSendChainRound(context.Background(), rt, tx, loadWebshopTx(t, tx))
				return err
			})
		},
		"admit": func(t *testing.T, rt Runtime) error {
			b := loadWebshop(t, rt)
			b.QueuedAt, b.State = rt.Now(), store.StateActive
			if err := rt.Store.Save(b); err != nil {
				t.Fatal(err)
			}
			return Admit(context.Background(), rt, "webshop")
		},
		"a served check": func(t *testing.T, rt Runtime) error {
			b := loadWebshop(t, rt)
			b.Worktree = b.CWD
			if err := rt.Store.Save(b); err != nil {
				t.Fatal(err)
			}
			_, _, err := ServedCheckStart(context.Background(), rt, "webshop", remote.CreateCheckRequest{ID: "c1", Command: "make check"})
			return err
		},
		"a rebind": func(t *testing.T, rt Runtime) error {
			b := loadWebshop(t, rt)
			_, _, err := resumeApplyCommit(rt, BindOptions{Name: "webshop"}, b.MasterMind, b, b.Builder, resolve.Resolution{}, true, false, "")
			return err
		},
	} {
		for ticks := range 2 {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				rt, fr, _ := dieStarting(t, "a verify consult")
				started := fr.started
				for range ticks {
					tickOnce(t, rt)
				}
				if err := verb(t, rt); !errors.Is(err, ErrStartUnsettled) || !errors.Is(err, refusal.ErrRefused) || !strings.Contains(err.Error(), "relevo unbind webshop") {
					t.Errorf("%s = %v after %d ticks, want it refused with the way out", name, err, ticks)
				}
				if fr.started != started {
					t.Errorf("%s started %d processes", name, fr.started-started)
				}
			})
		}
	}
}

// TestAServersUnsettledStartKeepsItsWords: the server's human is told what to look for,
// and the client's is the one who reads it.
func TestAServersUnsettledStartKeepsItsWords(t *testing.T) {
	t.Parallel()
	const words = "relevo died while it started something"
	refused := &client.HTTPError{Status: 409, Body: remote.ErrorBody{Code: remote.CodeStartUnsettled, Message: words}}
	fr := &fakeRemote{
		whoAmIResp: remote.WhoAmI{Features: []string{remote.FeatureStop}},
		stopErr:    refused, doneErr: refused, chainStopErr: refused, chainDoneErr: refused,
	}
	rt, _ := remoteStopFixture(t, fr)
	c := db.ChainRow{Name: "shop", Server: "zen", Status: string(workflow.StatusRunning)}
	for name, tc := range map[string]struct {
		verb func() error
		want error
	}{
		"stop":       {func() error { _, err := Stop(context.Background(), rt, "api", StopOptions{}); return err }, ErrStartUnsettled},
		"done":       {func() error { _, err := Done(context.Background(), rt, "api"); return err }, ErrStartUnsettled},
		"chain stop": {func() error { _, err := chainServerStop(context.Background(), rt, c); return err }, ErrChainUnsettled},
		"chain done": {func() error { _, err := chainServerPostDone(context.Background(), rt, c); return err }, ErrChainUnsettled},
	} {
		if err := tc.verb(); !errors.Is(err, tc.want) || err.Error() != words {
			t.Errorf("%s = %v, want %v with the server's words", name, err, tc.want)
		}
	}
	// In a chain, the verbs that release the start are the chain's.
	c = testChainRow("shop")
	c.Server, c.Status = "zen", string(workflow.StatusHalted)
	b, err := rt.Store.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Store.WithLock(func(tx *store.Tx) error { return tx.CreateChain(c, []store.Binding{b}) }); err != nil {
		t.Fatal(err)
	}
	if _, err := Stop(context.Background(), rt, "api", StopOptions{}); !errors.Is(err, ErrChainUnsettled) || err.Error() != words {
		t.Errorf("stop of a member = %v, want ErrChainUnsettled with the server's words", err)
	}
}

// TestUnbindStopsEveryProcessOfTheBinding: once the record is gone, nothing names them.
func TestUnbindStopsEveryProcessOfTheBinding(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"a gate", "a served check", "a verify consult"} {
		for _, how := range []string{"", "ended", "the kill fails", "nobody can tell", "its scope stays"} {
			t.Run(kind+" "+how, func(t *testing.T) {
				t.Parallel()
				rt, act := startOf(t, kind)
				fr := runnerOf(t, rt)
				rt.Scope = &spawn.ScopeSpec{CPUWeight: 100}
				act(t, rt)
				h := fr.handles[len(fr.handles)-1]
				unit := fr.specs[len(fr.specs)-1].Scope.Unit
				fr.scopeActive = map[string]bool{unit: true}
				b := loadWebshop(t, rt)
				b.Builder.PID, b.Worktree = 0, t.TempDir()
				if err := rt.Store.Save(b); err != nil {
					t.Fatal(err)
				}
				judged := 0
				rt.Git = &fakeGit{onDirty: func() { judged = len(fr.kills) }}
				failed := ""
				switch how {
				case "ended":
					fr.script(h.PID, false)
				case "the kill fails":
					fr.killErr = errors.New("still there")
					failed = "still there"
				case "nobody can tell":
					fr.aliveErr = errors.New("no ps")
					failed = "no ps"
				case "its scope stays":
					fr.scopeStopErr = errors.New("no systemd")
					failed = "no systemd"
				}
				res, err := Unbind(context.Background(), rt, "webshop", false)
				if err != nil {
					t.Fatal(err)
				}
				if failed != "" {
					if strings.Count(res.ProcessErr, failed) != 1 || !strings.Contains(res.ProcessErr, strconv.Itoa(h.PID)) {
						t.Errorf("ProcessErr = %q, want it to name the process and %q once", res.ProcessErr, failed)
					}
					return
				}
				wantKills := 1
				if how == "ended" {
					wantKills = 0
				}
				if len(fr.kills) != wantKills || (wantKills == 1 && fr.kills[0] != h) || judged != wantKills || res.ProcessErr != "" {
					t.Errorf("killed %v, %d of them before the tree was judged, ProcessErr %q; want %v stopped %d times", fr.kills, judged, res.ProcessErr, h, wantKills)
				}
				if !slices.Equal(fr.scopeStops, []string{unit}) {
					t.Errorf("scopes ended = %v, want %s", fr.scopeStops, unit)
				}
			})
		}
	}
}

// TestUnbindJudgesTheTreeOnceItsStartIsStopped: a builder nobody knew of yet would write
// into the tree after it was called clean.
func TestUnbindJudgesTheTreeOnceItsStartIsStopped(t *testing.T) {
	t.Parallel()
	rt, fr, clock := dieStarting(t, "send")
	b := loadWebshop(t, rt)
	b.Worktree = t.TempDir()
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	fr.findErr = nil
	clock.now = clock.now.Add(time.Minute)
	killed := -1
	rt.Git = &fakeGit{onDirty: func() { killed = len(fr.kills) }}
	if _, err := Unbind(context.Background(), rt, "webshop", false); err != nil {
		t.Fatal(err)
	}
	if killed != 1 || len(fr.kills) != 1 {
		t.Errorf("%d processes were stopped when the tree was judged, %d at the end; want the one both times", killed, len(fr.kills))
	}
}

// TestTheSweepStopsEveryProcessOfADoneBinding: done stops the builder alone, so a gate may
// run in a tree that the sweep takes away.
func TestTheSweepStopsEveryProcessOfADoneBinding(t *testing.T) {
	t.Parallel()
	for _, dryRun := range []bool{false, true} {
		for _, killFails := range []bool{false, true} {
			rt, act := startOf(t, "a gate")
			fr := runnerOf(t, rt)
			act(t, rt)
			b := loadWebshop(t, rt)
			b.State, b.Worktree = store.StateDone, t.TempDir()
			if err := rt.Store.Save(b); err != nil {
				t.Fatal(err)
			}
			if killFails {
				fr.killErr = errors.New("still there")
			}
			judged := -1
			rt.Git = &fakeGit{onDirty: func() { judged = len(fr.kills) }}
			got, err := housekeep.GC(context.Background(), HousekeepDeps(rt), housekeep.GCOptions{AllMasterMinds: true, DryRun: dryRun})
			if err != nil || len(got) != 1 {
				t.Fatalf("GC = %+v, %v", got, err)
			}
			want := 1
			if dryRun || killFails {
				want = 0
			}
			if len(fr.kills) != want || judged != want {
				t.Errorf("dry run %t, kill fails %t: killed %v, %d of them before the tree was judged; want %d", dryRun, killFails, fr.kills, judged, want)
			}
			if told := strings.Contains(got[0].ProcessErr, "gate pid") && strings.Contains(got[0].ProcessErr, "still there"); told != (killFails && !dryRun) {
				t.Errorf("dry run %t, kill fails %t: ProcessErr = %q", dryRun, killFails, got[0].ProcessErr)
			}
		}
	}
}

// TestAResumeThatIsUndoneStopsWhatItStarted: the member's record goes, or goes back to one
// that names no process.
func TestAResumeThatIsUndoneStopsWhatItStarted(t *testing.T) {
	t.Parallel()
	cause := errors.New("the write failed")
	for how, want := range map[string]int{"added": 1, "swapped": 1, "swapped, and nothing started": 0, "the kill fails": 0} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			rt, act := startOf(t, "send")
			fr := runnerOf(t, rt)
			before := loadWebshop(t, rt)
			act(t, rt)
			snap := &chainResumeSnapshot{swapped: map[string]store.Binding{}}
			switch how {
			case "swapped":
				snap.recordSwapped(before)
			case "swapped, and nothing started":
				snap.recordSwapped(loadWebshop(t, rt))
			case "the kill fails":
				fr.killErr = errors.New("still there")
				snap.recordAdded("webshop")
			default:
				snap.recordAdded("webshop")
			}
			err := rt.Store.WithLock(func(tx *store.Tx) error {
				return snap.stopStarted(context.Background(), rt, tx, cause)
			})
			if !errors.Is(err, cause) || errors.Is(err, fr.killErr) != (fr.killErr != nil) {
				t.Errorf("stopStarted = %v, want the cause and what could not be stopped", err)
			}
			if len(fr.kills) != want {
				t.Errorf("killed %v, want %d", fr.kills, want)
			}
		})
	}
}

// TestAResumeThatFailsAfterItsSendLeavesNoProcess: the send worked, and what came after it
// did not.
func TestAResumeThatFailsAfterItsSendLeavesNoProcess(t *testing.T) {
	t.Parallel()
	rt, act := startOf(t, "send")
	act(t, rt)
	snap := &chainResumeSnapshot{origRow: db.ChainRow{Name: "shop"}, swapped: map[string]store.Binding{}}
	snap.recordAdded("webshop")
	prep := chainResumePrepared{snap: snap, toConfirm: []pendingDelivery{{member: "webshop", idx: 9999}}}
	err := rt.Store.WithLock(func(tx *store.Tx) error {
		_, err := chainResumeApplyActionsLocked(context.Background(), rt, tx, ResumeOptions{}, prep, chainResumePlan{})
		return err
	})
	if err == nil {
		t.Fatal("the resume worked, want it undone")
	}
	if _, lerr := rt.Store.Load("webshop"); !errors.Is(lerr, store.ErrNotFound) {
		t.Errorf("Load = %v, want the added member gone", lerr)
	}
	if fr := runnerOf(t, rt); len(fr.kills) != 1 {
		t.Errorf("killed %v, want the process that was started", fr.kills)
	}
}
