package relevo

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/launch"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// checkAfterBuildFlow starts its check from a member's close.
const checkAfterBuildFlow = `{
  "name": "checkafterbuild",
  "inputs": {"plans": "required"},
  "start": "plans",
  "steps": {
    "plans": {"for-each": "plans", "on": {"next": "build", "empty": "done"}},
    "build": {"run": "builder", "seed": "{{plans.current}}", "on": {"done": "check"}},
    "check": {"check": "true", "on": {"green": "done", "red": {"halt": "red"}}}
  }
}
`

// checkAfterRedFlow leaves a red check for another one when the red repeats itself.
const checkAfterRedFlow = `{
  "name": "checkafterred",
  "inputs": {"plans": "required"},
  "start": "plans",
  "steps": {
    "plans": {"for-each": "plans", "on": {"next": "build", "empty": "done"}},
    "build": {"run": "builder", "seed": "{{plans.current}}", "on": {"done": "first"}},
    "first": {"check": "false", "on": {"green": {"halt": "green"}, "red": "repair"}},
    "repair": {"run": "builder", "seed": "shipped:repair", "budget": {"max": 5, "per": "plans", "then": "check"}, "on": {"done": "first"}},
    "check": {"check": "true", "on": {"green": "done", "red": {"halt": "red"}}}
  }
}
`

// A chainDeath is a chain whose relevo died in the start of check run, on a machine where
// nobody can tell whether the process runs.
type chainDeath struct {
	rt    Runtime
	fr    *fakeRunner
	clock *fakeClock
	d     *Daemon
	run   int
	// before is how often a process was started by then, and token the last one's.
	before int
	token  string
}

// The closes that lead to a check, with the number of the run that follows.
var chainDeaths = map[string]int{"after a round": 1, "after a cleanup": 2, "after a check that repeats its red": 3, "in the second run of a check": 1}

func dieInCheck(t *testing.T, how string) *chainDeath {
	t.Helper()
	rt, _ := chainRuntime(t)
	fr := runnerOf(t, rt)
	// The fake runner starts its processes at this time.
	clock := &fakeClock{now: time.Unix(1_700_004_000, 0)}
	rt = withClock(rt, clock)
	launch.SettleWith(rt.Store, fr, rt.Now)
	flow := checkAfterBuildFlow
	switch how {
	case "after a cleanup":
		flow = cleanupFlow
	case "after a check that repeats its red":
		flow = checkAfterRedFlow
	}
	startFlowChain(t, rt, flow)
	end := func() { chainBuilderClose(t, rt, "shop", chainDoneBody()) }
	switch how {
	case "after a cleanup":
		end()
		end = func() { chainRedCheck(t, rt, "shop", "dirty tree\n") }
	case "after a check that repeats its red":
		end()
		chainRedCheck(t, rt, "shop", "broken\n")
		end()
		end = func() { chainRedCheck(t, rt, "shop", "broken\n") }
	case "in the second run of a check":
		end()
		_, row := flowCheckRun(t, rt, "shop")
		fr.script(row.PID, false)
		rt.StartedAt, rt.Watched = time.Unix(row.StartedAt+60, 0), NewWatched()
		end = func() { tickChainChecks(context.Background(), rt) }
	}
	fr.diesAt = fr.started + 1
	survive(end)
	if fr.started != fr.diesAt {
		t.Fatalf("%d starts, want the one that dies to be number %d", fr.started, fr.diesAt)
	}
	fr.findErr = spawn.ErrRunnerUnknown
	return &chainDeath{
		rt: rt, fr: fr, clock: clock, d: NewDaemon(rt, time.Second), run: chainDeaths[how],
		before: fr.started, token: string(fr.specs[len(fr.specs)-1].Token),
	}
}

func (c *chainDeath) tick(t *testing.T, n int) {
	t.Helper()
	for range n {
		if err := c.d.Tick(context.Background()); err != nil {
			t.Fatalf("Tick: %v", err)
		}
	}
}

// halted asserts that the chain waits for a human because of its check, and that its
// builder, which has the same name, does not.
func (c *chainDeath) halted(t *testing.T) {
	t.Helper()
	row := flowChainRow(t, c.rt)
	for _, want := range []string{"check run " + string(rune('0'+c.run)), "(step check)", "relevo chain --resume --name shop", "relevo done shop"} {
		if row.Status != string(workflow.StatusHalted) || !strings.Contains(row.Reason, want) {
			t.Errorf("chain is %s for %q, want it halted with %q", row.Status, row.Reason, want)
		}
	}
	if b := chainBinding(t, c.rt, "shop"); b.State != store.StateActive || b.Halt != "" {
		t.Errorf("the builder is %s for %q, want it left alone", b.State, b.Halt)
	}
	c.untouched(t)
	doc, err := ChainTrace(context.Background(), c.rt, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(recorded(t, c.rt)+row.Reason+RenderTrace(doc), c.token) {
		t.Error("the token is on record outside the private file")
	}
}

// untouched asserts that nothing was started beside the check, and that it was not killed.
func (c *chainDeath) untouched(t *testing.T) {
	t.Helper()
	if c.fr.started != c.before || slices.Contains(c.fr.kills, c.fr.handles[c.before-1]) {
		t.Errorf("%d more starts, killed %v; want the check left alone", c.fr.started-c.before, c.fr.kills)
	}
}

// green ends the running check and asserts that the chain finishes with it.
func (c *chainDeath) green(t *testing.T) {
	t.Helper()
	c.tick(t, 2)
	chainGreenCheck(t, c.rt, "shop")
	if row := flowChainRow(t, c.rt); row.Status != string(workflow.StatusDone) {
		t.Errorf("chain is %s (%q) after a green check, want done", row.Status, row.Reason)
	}
	if n := len(openRunners(t, c.rt)); n != 0 {
		t.Errorf("%d starts are open at the end", n)
	}
}

// TestAnUnsettledCheckHaltsItsChainUntilAHumanSaysSo follows the advice of the halt to the
// end, through whole ticks of the daemon.
func TestAnUnsettledCheckHaltsItsChainUntilAHumanSaysSo(t *testing.T) {
	t.Parallel()
	for how := range chainDeaths {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			c := dieInCheck(t, how)
			c.tick(t, 3)
			c.halted(t)
			writes := dbtest.CountWrites(t, c.rt.Store.StoresDir())
			for range 5 {
				c.clock.now = c.clock.now.Add(40 * time.Second)
				c.tick(t, 1)
			}
			if rows := writes.Rows(t); len(rows) != 0 {
				t.Errorf("ticks that wait changed %v", rows)
			}
			if _, err := ChainStop(context.Background(), c.rt, "shop"); !errors.Is(err, chain.ErrChainHalted) {
				t.Errorf("ChainStop = %v, want it to name the halt", err)
			}

			if _, err := ChainResume(context.Background(), c.rt, ResumeOptions{Name: "shop"}); err != nil {
				t.Fatalf("ChainResume: %v", err)
			}
			if row := loadChainCheck(t, c.rt, c.run); row.Result != chainCheckStopped || !strings.Contains(row.Note, "cannot tell") {
				t.Errorf("the old run = %+v, want it stopped with what is not known", row)
			}
			if run, row := flowCheckRun(t, c.rt, "shop"); run != c.run+1 || row.Step != "check" || c.fr.started != c.before+1 {
				t.Errorf("run %d of %s is in flight after %d more starts; want one new check", run, row.Step, c.fr.started-c.before)
			}
			c.green(t)
		})
	}
}

// TestACheckFoundLaterGoesOnWithAResume: it is the chain's run again, so nothing is
// started beside it.
func TestACheckFoundLaterGoesOnWithAResume(t *testing.T) {
	t.Parallel()
	for how := range chainDeaths {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			c := dieInCheck(t, how)
			c.tick(t, 2)
			c.halted(t)
			c.fr.findErr = nil
			c.clock.now = c.clock.now.Add(time.Minute)
			c.tick(t, 2)
			c.halted(t)
			if row := loadChainCheck(t, c.rt, c.run); row.PID != c.fr.handles[len(c.fr.handles)-1].PID || row.Result != "" {
				t.Errorf("the run = %+v, want it running", row)
			}
			if _, err := ChainResume(context.Background(), c.rt, ResumeOptions{Name: "shop"}); err != nil {
				t.Fatalf("ChainResume: %v", err)
			}
			if run, _ := flowCheckRun(t, c.rt, "shop"); run != c.run {
				t.Errorf("run %d is in flight, want the one that was found", run)
			}
			c.untouched(t)
			c.green(t)
		})
	}
}

func TestDoneClosesAChainWithAnUnsettledCheck(t *testing.T) {
	t.Parallel()
	c := dieInCheck(t, "after a round")
	c.tick(t, 1)
	c.halted(t)
	if _, err := ChainDone(context.Background(), c.rt, "shop"); err != nil {
		t.Fatalf("ChainDone: %v", err)
	}
	if row := flowChainRow(t, c.rt); row.Status != string(workflow.StatusDone) || len(openRunners(t, c.rt)) != 0 {
		t.Errorf("chain is %s with %d open starts, want it done with none", row.Status, len(openRunners(t, c.rt)))
	}
	c.tick(t, 2)
	if row := flowChainRow(t, c.rt); row.Status != string(workflow.StatusDone) {
		t.Errorf("chain is %s after a tick, want done", row.Status)
	}
}

// TestNoVerbLetsGoOfACheckItHasNotNamed covers a chain that no tick has halted yet, or
// that ended for another reason: whoever ends or resumes it has to be told first.
func TestNoVerbLetsGoOfACheckItHasNotNamed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status workflow.Status
		verb   func(Runtime) error
		want   error
	}{
		"stop": {workflow.StatusRunning, func(rt Runtime) error {
			_, err := ChainStop(context.Background(), rt, "shop")
			return err
		}, ErrChainUnsettled},
		"done": {workflow.StatusStopped, func(rt Runtime) error {
			_, err := ChainDone(context.Background(), rt, "shop")
			return err
		}, ErrChainUnsettled},
		"resume": {workflow.StatusHalted, func(rt Runtime) error {
			_, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop"})
			return err
		}, ErrChainStillHalted},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := dieInCheck(t, "after a cleanup")
			if tc.status != workflow.StatusRunning {
				chainSetEnded(t, c.rt, tc.status)
			}
			err := tc.verb(c.rt)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "check run 2") || strings.Contains(err.Error(), c.token) {
				t.Errorf("%s = %v, want %v with the check", name, err, tc.want)
			}
			c.halted(t)
			if len(openRunners(t, c.rt)) != 1 {
				t.Error("the start was let go")
			}
		})
	}
}

// TestNothingStartsBesideAnUnsettledCheck covers a member that closes between two sweeps.
func TestNothingStartsBesideAnUnsettledCheck(t *testing.T) {
	t.Parallel()
	c := dieInCheck(t, "after a cleanup")
	flowAdvance(t, c.rt, workflow.Event{Kind: workflow.EventCheckClosed, Step: "cleanup-round", Run: 1, Result: "done"})
	c.halted(t)
}

// TestAnUnsettledCheckIsToldBeforeItsMember: the member's reason leads to verbs that know
// nothing of the check.
func TestAnUnsettledCheckIsToldBeforeItsMember(t *testing.T) {
	t.Parallel()
	c := dieInCheck(t, "after a cleanup")
	b := chainBinding(t, c.rt, "shop")
	b.State, b.Halt = store.StateNeedsYou, "something else"
	if err := c.rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	c.tick(t, 1)
	if row := flowChainRow(t, c.rt); row.Status != string(workflow.StatusHalted) || !strings.Contains(row.Reason, "check run 2") {
		t.Errorf("chain is %s for %q, want it halted for its check", row.Status, row.Reason)
	}
}

// chainSetEnded has the chain end for a reason of its own.
func chainSetEnded(t *testing.T, rt Runtime, status workflow.Status) {
	t.Helper()
	chainSetWorkflowState(t, rt, func(st *workflow.State) { st.Status = status })
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		row, err := tx.Chain("shop")
		if err != nil {
			return err
		}
		row.Status, row.Reason = string(status), "something else"
		return tx.ChainPut(row)
	}); err != nil {
		t.Fatal(err)
	}
}
