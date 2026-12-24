package relevo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/launch"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// everyStepFlow goes from each kind of step to each other that a chain starts something
// in. The first run of its check is red.
const everyStepFlow = `{
  "name": "everystep",
  "inputs": {"plans": "required"},
  "start": "plans",
  "steps": {
    "plans": {"for-each": "plans", "on": {"next": "build", "empty": "done"}},
    "build": {"run": "builder", "seed": "{{plans.current}}", "on": {"done": "polish"}},
    "polish": {"run": "builder", "seed": "polish the build", "on": {"done": "tidy"}},
    "tidy": {"cleanup": "make tidy", "on": {"done": "sweep"}},
    "sweep": {"cleanup": "make sweep", "on": {"done": "check"}},
    "check": {"check": "make check", "on": {"green": "last", "red": "repair"}},
    "repair": {"run": "builder", "seed": "shipped:repair", "budget": {"max": 5, "per": "plans", "then": {"halt": "spent"}}, "on": {"done": "check"}},
    "last": {"check": "make last", "on": {"green": "review", "red": {"halt": "red"}}},
    "review": {"run": "assistant", "seed": "review the build", "on": {"verdict=pass": "again", "verdict=changes": {"halt": "changes"}}},
    "again": {"run": "assistant", "seed": "review it again", "on": {"verdict=pass": "close", "verdict=changes": {"halt": "changes"}}},
    "close": {"run": "builder", "seed": "close it", "on": {"done": "done"}}
  }
}
`

// everyStep is what everyStepFlow starts, in order.
var everyStep = []string{"build", "polish", "tidy", "sweep", "check", "repair", "check again", "last", "review", "again", "close"}

// shortFlows have between them each kind of step that a verb can stop or start again: a
// round of either shape, also after one of the same member, a cleanup and a check.
var shortFlows = map[string][]string{
	cleanupFlow:    {"a build", "a cleanup", "a check"},
	sameMemberFlow: {"a build", "the same builder", "a reader", "the same reader"},
}

// A flowRun drives a chain from its start to its end. Its processes do what real ones do:
// they leave their files and end, whether or not a relevo knows them.
type flowRun struct {
	rt    Runtime
	fr    *fakeRunner
	clock *fakeClock
	d     *Daemon
}

func newFlowRun(t *testing.T) *flowRun {
	t.Helper()
	rt, _ := chainRuntime(t)
	// The fake runner starts its processes at this time.
	clock := &fakeClock{now: time.Unix(1_700_004_000, 0)}
	rt = withClock(rt, clock)
	fr := runnerOf(t, rt)
	launch.SettleWith(rt.Store, fr, rt.Now)
	return &flowRun{rt: rt, fr: fr, clock: clock, d: NewDaemon(rt, time.Second)}
}

func (r *flowRun) tick(t *testing.T, n int) {
	t.Helper()
	for range n {
		if err := r.d.Tick(context.Background()); err != nil {
			t.Fatalf("Tick: %v", err)
		}
	}
}

// end lets the process that was started last do its work, and returns the act of the
// relevo that sees it.
func (r *flowRun) end(t *testing.T) func() {
	t.Helper()
	i := len(r.fr.specs) - 1
	log, pid := r.fr.specs[i].LogPath, r.fr.handles[i].PID
	// One that has ended is killed as a stray now and then, which does no harm.
	if slices.Contains(r.fr.kills, r.fr.handles[i]) {
		t.Errorf("killed %d, which was still at work", pid)
	}
	r.fr.script(pid, false)
	members, err := r.rt.Store.ChainMembers("shop")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		b := chainBinding(t, r.rt, m.Binding)
		if r.rt.Store.StreamPath(b.Name, b.Round) != log {
			continue
		}
		path, body := r.rt.Store.ReportPath(b.Name, b.Round), chainDoneBody()
		if b.Shape == store.ShapeReader {
			// Its verdict stays in what it said, as relevo takes the block out of the file.
			path, body = r.rt.Store.OutputPath(b.Name, b.Round, b.WriterRole(), readerOutputLabel(r.rt, b)), chainVerdictBody("pass")
			writeTestFile(t, log, fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":%q}]}}`+"\n", body))
		}
		writeTestFile(t, path, body)
		touch(t, r.rt.Store.DonePath(b.Name, b.Round))
		return func() { chainReconcile(t, r.rt, b.Name) }
	}
	code, red := 0, false
	for run := 1; ; run++ {
		row, err := r.rt.Store.ChainCheck("shop", run)
		if err != nil {
			t.Fatalf("no run writes to %s: %v", log, err)
		}
		if row.Log != log {
			red = red || row.Result == "fail"
			continue
		}
		if row.Command == "false" || row.Command == "make check" && !red {
			code = 1
		}
		break
	}
	writeTestFile(t, log, "what it printed\n")
	r.fr.exit(pid, code)
	// A process that was never known by its pid has left its code in its log.
	r.fr.exit(spawn.EndedPID, code)
	return func() { tickChainChecks(context.Background(), r.rt) }
}

func writeTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// until drives the chain until start number n, counted from one, is about to be made by
// the act it returns. It returns nil for a chain that ends before.
func (r *flowRun) until(t *testing.T, flow string, n int) func() {
	t.Helper()
	if n == 1 {
		// A start that fails is told of without ending the test, which may go on from it.
		return func() {
			if _, err := tryFlowChain(t, r.rt, flow); err != nil {
				t.Errorf("chainStartDefinition: %v", err)
			}
		}
	}
	if _, err := r.rt.Store.Chain("shop"); errors.Is(err, store.ErrNotFound) {
		startFlowChain(t, r.rt, flow)
	}
	for range 2 * len(everyStep) {
		r.tick(t, 2)
		if row := flowChainRow(t, r.rt); row.Status != string(workflow.StatusRunning) {
			return nil
		}
		act := r.end(t)
		if r.fr.started == n-1 {
			return act
		}
		act()
	}
	t.Fatalf("the chain does not end: %s", flowChainRow(t, r.rt).StateJSON)
	return nil
}

// dieIn has the relevo die in start number n, with its process there.
func (r *flowRun) dieIn(t *testing.T, flow string, n int) {
	t.Helper()
	act := r.until(t, flow, n)
	if act == nil {
		t.Fatalf("the chain ends before start %d", n)
	}
	r.fr.diesAt = n
	survive(act)
	if r.fr.started != n {
		t.Fatalf("%d starts, want the one that dies to be number %d", r.fr.started, n)
	}
}

// forget makes the last start one that relevo died before, where no process was made.
func (r *flowRun) forget() {
	last := len(r.fr.specs) - 1
	delete(r.fr.alive, r.fr.handles[last].PID)
	r.fr.specs, r.fr.handles = r.fr.specs[:last], r.fr.handles[:last]
	r.fr.started--
	r.fr.nextPID--
	r.fr.diesAt = 0
}

// finished drives the chain on and asserts that it has come to its end as want did.
func (r *flowRun) finished(t *testing.T, want *flowRun) {
	t.Helper()
	r.until(t, "", -1)
	row := flowChainRow(t, r.rt)
	if row.Status != string(workflow.StatusDone) || r.fr.started != want.fr.started {
		t.Errorf("chain is %s (%q) after %d starts, want it done after %d; its state is %s",
			row.Status, row.Reason, r.fr.started, want.fr.started, row.StateJSON)
	}
	if w, g := flowRecord(t, want.rt), flowRecord(t, r.rt); w != g {
		t.Errorf("the chain went another way:\n%s", firstDifference(w, g))
	}
	if n := len(openRunners(t, r.rt)); n != 0 {
		t.Errorf("%d starts are open at the end", n)
	}
}

// flowRecord is what a chain did: its trace, its state, its runs and its members' rounds.
// The pid of a process that ended unseen is not known, nor how long it ran.
func flowRecord(t *testing.T, rt Runtime) string {
	t.Helper()
	var out strings.Builder
	row := flowChainRow(t, rt)
	fmt.Fprintf(&out, "chain %s %q %s\n", row.Status, row.Reason, row.StateJSON)
	events, err := rt.Store.ChainEvents("shop")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		e.ChainID = ""
		fmt.Fprintf(&out, "event %+v\n", e)
	}
	for run := 1; ; run++ {
		c, err := rt.Store.ChainCheck("shop", run)
		if err != nil {
			break
		}
		fmt.Fprintf(&out, "run %d %s visit %d: %s %q\n", c.Run, c.Step, c.Visit, c.Result, c.Note)
	}
	members, err := rt.Store.ChainMembers("shop")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		fmt.Fprintf(&out, "%s is in round %d\n", m.Binding, chainBinding(t, rt, m.Binding).Round)
		for _, e := range chainLog(t, rt, m.Binding) {
			fmt.Fprintf(&out, "entry of round %d: %s %s %q\n", e.Round, e.Direction, e.Kind, e.Note)
		}
	}
	return durationMS.ReplaceAllString(strings.ReplaceAll(out.String(), rt.Store.Root(), "<root>"), "")
}

var durationMS = regexp.MustCompile(`"duration_ms":-?\d+,`)

func undisturbed(t *testing.T, flow string) *flowRun {
	t.Helper()
	r := newFlowRun(t)
	if r.until(t, flow, -1); flowChainRow(t, r.rt).Status != string(workflow.StatusDone) {
		row := flowChainRow(t, r.rt)
		t.Fatalf("the chain is %s (%q) after %d starts, want it done", row.Status, row.Reason, r.fr.started)
	}
	return r
}

// The ends a start can have that its relevo did not see.
var unseen = map[string]func(*testing.T, *flowRun){
	"the process runs": func(*testing.T, *flowRun) {},
	"the process ended": func(t *testing.T, r *flowRun) {
		r.end(t)
	},
	"no process was made": func(_ *testing.T, r *flowRun) { r.forget() },
}

// TestADeathInAnyStepOfAChainLosesNothing: whatever a chain was starting, the next relevo
// brings it to the end it would have had.
func TestADeathInAnyStepOfAChainLosesNothing(t *testing.T) {
	t.Parallel()
	for flow, steps := range map[string][]string{
		everyStepFlow:     everyStep,
		checkAfterRedFlow: {"build", "first", "repair", "first again", "the check after a repeated red"},
	} {
		want := undisturbed(t, flow)
		if want.fr.started != len(steps) {
			t.Fatalf("%d starts, want %v", want.fr.started, steps)
		}
		for i, step := range steps {
			for how, left := range unseen {
				t.Run(step+", "+how, func(t *testing.T) {
					t.Parallel()
					r := newFlowRun(t)
					r.dieIn(t, flow, i+1)
					left(t, r)
					// The start may be settled under any lock, and not only the sweep's.
					tickChainChecks(context.Background(), r.rt)
					r.tick(t, 2)
					if r.fr.started < i+1 {
						t.Fatalf("%d starts after the death, want the step made up for", r.fr.started)
					}
					writes := dbtest.CountWrites(t, r.rt.Store.StoresDir())
					r.tick(t, 3)
					if rows := writes.Rows(t); len(rows) != 0 {
						t.Errorf("ticks that wait changed %v", rows)
					}
					r.finished(t, want)
				})
			}
		}
	}
}

// diesAtPoint has the relevo die at point number n of act, and reports whether act came so
// far. A point is wherever it asks for the time or reads a binding or a log, which it does
// between the writes that close a round and start the next step.
func (r *flowRun) diesAtPoint(n int, act func()) bool {
	next := r.rt
	point := func(string) {
		if n--; n == 0 {
			panic(errRelevoDied)
		}
	}
	r.rt.Now = func() time.Time {
		point("")
		return next.Now()
	}
	r.rt.Store.SetLoadHook(point)
	r.rt.Store.SetReadLogHook(point)
	survive(act)
	r.rt.Store.SetLoadHook(nil)
	r.rt.Store.SetReadLogHook(nil)
	r.rt = next
	return n <= 0
}

func TestADeathBetweenAnyTwoWritesOfACloseLosesNothing(t *testing.T) {
	t.Parallel()
	want := undisturbed(t, sameMemberFlow)
	plan := firstPrompt(t, want)
	for closing, start := range map[string]int{"the chain's own start": 1, "the builder": 2, "a reader": 4} {
		for n := 1; ; n++ {
			r := newFlowRun(t)
			if !r.diesAtPoint(n, r.until(t, sameMemberFlow, start)) {
				break
			}
			// A start that died before the chain was saved has left nothing to go on with.
			if _, err := r.rt.Store.Chain("shop"); errors.Is(err, store.ErrNotFound) {
				continue
			}
			if r.halfClosed(t) {
				continue
			}
			t.Run(fmt.Sprintf("%s, %d", closing, n), func(t *testing.T) {
				t.Parallel()
				r.finished(t, want)
				if got := firstPrompt(t, r); got != plan {
					t.Errorf("the builder was handed %q, want the plan %q", got, plan)
				}
			})
		}
	}
}

// TestADeathInTheCreateOfAServedChainLosesNothing: the next tick hands plan 1 to the
// builder, once.
func TestADeathInTheCreateOfAServedChainLosesNothing(t *testing.T) {
	t.Parallel()
	create := func(r *flowRun) func() {
		plan, err := ServedChainPreflight(r.rt, servedChainRequest(t, r.rt, "shop", nil))
		if err != nil {
			t.Fatalf("ServedChainPreflight: %v", err)
		}
		return func() {
			if _, err := ServedChainCreate(context.Background(), r.rt, plan, r.rt.Store.WorktreePath("shop")); err != nil {
				t.Errorf("ServedChainCreate: %v", err)
			}
		}
	}
	want := &flowRun{}
	want.rt, _, _ = servedChainRuntime(t)
	create(want)()
	for n := 1; ; n++ {
		r := &flowRun{}
		r.rt, _, _ = servedChainRuntime(t)
		if !r.diesAtPoint(n, create(r)) {
			break
		}
		if _, err := r.rt.Store.Chain("shop"); errors.Is(err, store.ErrNotFound) {
			continue
		}
		for range 2 {
			tickOnce(t, r.rt)
		}
		if w, g := flowRecord(t, want.rt), flowRecord(t, r.rt); w != g {
			t.Errorf("after a death at %d the chain went another way:\n%s", n, firstDifference(w, g))
		}
		if got, plan := firstPrompt(t, r), firstPrompt(t, want); got != plan {
			t.Errorf("after a death at %d the builder was handed %q, want the plan %q", n, got, plan)
		}
	}
}

// firstPrompt is what the chain's first round was handed.
func firstPrompt(t *testing.T, r *flowRun) string {
	t.Helper()
	body, err := r.rt.Store.ReadFile(r.rt.Store.PromptPath("shop", 1))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// A refusing runner cannot start one command.
type refusing struct {
	*fakeRunner
	command string
}

func (n refusing) Start(ctx context.Context, spec spawn.ProcSpec) (spawn.ProcHandle, error) {
	if strings.Contains(strings.Join(spec.Argv, " "), n.command) {
		return spawn.ProcHandle{}, errors.New("no shell")
	}
	return n.fakeRunner.Start(ctx, spec)
}

// TestADeathAfterAFailedStartLosesNothing: there is no process then, so the failure is what
// the chain goes on from. A cleanup is skipped for it, and a check halts the chain, as it
// is not a red one.
func TestADeathAfterAFailedStartLosesNothing(t *testing.T) {
	t.Parallel()
	for what, tc := range map[string]struct {
		flow, command string
		starts        int
		status        workflow.Status
	}{
		"a cleanup": {cleanupFlow, "make clean", 2, workflow.StatusDone},
		// The builder has the word in its arguments, and not as a command.
		"a check": {flowCheckWorkflow, "true 2>&1", 1, workflow.StatusHalted},
	} {
		run := func() *flowRun {
			r := newFlowRun(t)
			r.rt.Runner = refusing{r.fr, tc.command}
			r.d = NewDaemon(r.rt, time.Second)
			return r
		}
		want := run()
		want.until(t, tc.flow, -1)
		if row := flowChainRow(t, want.rt); want.fr.started != tc.starts || row.Status != string(tc.status) {
			t.Fatalf("chain is %s (%q) after %d starts, want it %s after %d", row.Status, row.Reason, want.fr.started, tc.status, tc.starts)
		}
		for n := 1; ; n++ {
			r := run()
			if !r.diesAtPoint(n, r.until(t, tc.flow, 2)) {
				break
			}
			// A chain that has ended has only its notice left to send.
			if r.halfClosed(t) || flowChainRow(t, r.rt).Status != string(workflow.StatusRunning) {
				continue
			}
			t.Run(fmt.Sprintf("%s, %d", what, n), func(t *testing.T) {
				t.Parallel()
				r.until(t, "", -1)
				if w, g := flowRecord(t, want.rt), flowRecord(t, r.rt); w != g || r.fr.started != tc.starts {
					t.Errorf("%d starts, want %d, and the chain went another way:\n%s", r.fr.started, tc.starts, firstDifference(w, g))
				}
			})
		}
	}
}

// TestAStopAfterAFailedStartStartsNothing: a cleanup that could not start leads on to the
// next step, which a stop must not start on its way.
func TestAStopAfterAFailedStartStartsNothing(t *testing.T) {
	t.Parallel()
	for n := 1; ; n++ {
		r := newFlowRun(t)
		r.rt.Runner = refusing{r.fr, "make clean"}
		if !r.diesAtPoint(n, r.until(t, cleanupFlow, 2)) {
			break
		}
		if r.halfClosed(t) || r.fr.started != 1 {
			continue
		}
		if _, err := ChainStop(context.Background(), r.rt, "shop"); err != nil {
			t.Fatalf("ChainStop after a death at %d: %v", n, err)
		}
		if row := flowChainRow(t, r.rt); row.Status != string(workflow.StatusStopped) || r.fr.started != 1 {
			t.Errorf("after a death at %d chain is %s (%q) with %d starts, want it stopped with 1", n, row.Status, row.Reason, r.fr.started)
		}
	}
}

// TestARetryThatCannotStartHaltsItsChain: the retry of a check that ran out of time is made
// once, with or without a death in it, and a resume may make it again.
func TestARetryThatCannotStartHaltsItsChain(t *testing.T) {
	t.Parallel()
	run := func() (*flowRun, func()) {
		r := newFlowRun(t)
		r.until(t, flowCheckWorkflow, 2)()
		r.tick(t, 1)
		late := 2 * r.rt.Policy.GateTimeout()
		r.clock.Advance(late)
		// The fake runner takes the time of a start from its pid.
		r.fr.nextPID += int(late / time.Second)
		r.rt.Runner = refusing{r.fr, "true"}
		r.d = NewDaemon(r.rt, time.Second)
		return r, func() { tickChainChecks(context.Background(), r.rt) }
	}
	want, act := run()
	act()
	want.tick(t, 1)
	if row := flowChainRow(t, want.rt); row.Status != string(workflow.StatusHalted) || !strings.HasPrefix(row.Reason, "check check could not start: chain shop check 2: no shell") {
		t.Fatalf("chain is %s (%q), want it halted for the retry", row.Status, row.Reason)
	}
	for n := 1; ; n++ {
		r, act := run()
		if !r.diesAtPoint(n, act) {
			break
		}
		r.tick(t, 2)
		if w, g := flowRecord(t, want.rt), flowRecord(t, r.rt); w != g {
			t.Errorf("after a death at %d the chain went another way:\n%s", n, firstDifference(w, g))
		}
	}

	want.rt.Runner = want.fr
	want.d = NewDaemon(want.rt, time.Second)
	want.resume(t)
	want.ends(t, 3)
}

// TestARetryThatCannotBeRecordedHaltsItsChain: no process was refused then, and the sweep
// must not try for ever all the same.
func TestARetryThatCannotBeRecordedHaltsItsChain(t *testing.T) {
	t.Parallel()
	r := newFlowRun(t)
	r.until(t, flowCheckWorkflow, 2)()
	r.tick(t, 1)
	r.clock.Advance(2 * r.rt.Policy.GateTimeout())
	rawPrivate(t, r.rt, `CREATE TRIGGER refuse BEFORE INSERT ON runner BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	r.tick(t, 3)
	if row := flowChainRow(t, r.rt); row.Status != string(workflow.StatusHalted) || !strings.HasPrefix(row.Reason, "check check could not start: ") || r.fr.started != 2 {
		t.Errorf("chain is %s (%q) after %d starts, want it halted for the retry", row.Status, row.Reason, r.fr.started)
	}
	writes := dbtest.CountWrites(t, r.rt.Store.StoresDir())
	r.tick(t, 3)
	if rows := writes.Rows(t); len(rows) != 0 {
		t.Errorf("ticks that wait changed %v", rows)
	}
}

// halfClosed reports whether a member's round has its report on record and is still the
// binding's round: its close was cut off before the chain had a part in it.
func (r *flowRun) halfClosed(t *testing.T) bool {
	t.Helper()
	members, err := r.rt.Store.ChainMembers("shop")
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(members, func(m db.ChainMemberRow) bool {
		round := chainBinding(t, r.rt, m.Binding).Round
		return slices.ContainsFunc(chainLog(t, r.rt, m.Binding), func(e store.LogEntry) bool {
			return e.Round == round && e.Kind == store.KindReport
		})
	})
}

// TestAStopInTheStartOfAStepEndsThatStep: no daemon has seen the chain since the relevo
// died, so the stop is the first to bring it up to date.
func TestAStopInTheStartOfAStepEndsThatStep(t *testing.T) {
	t.Parallel()
	for flow, steps := range shortFlows {
		want := undisturbed(t, flow)
		for i, step := range steps {
			for _, how := range []string{"the process runs", "no process was made"} {
				t.Run(step+", "+how, func(t *testing.T) {
					t.Parallel()
					r := newFlowRun(t)
					r.dieIn(t, flow, i+1)
					unseen[how](t, r)
					var kills []spawn.ProcHandle
					if how == "the process runs" {
						kills = []spawn.ProcHandle{r.fr.handles[i]}
					}
					if _, err := ChainStop(context.Background(), r.rt, "shop"); err != nil {
						t.Fatalf("ChainStop: %v", err)
					}
					if !slices.Equal(r.fr.kills, kills) {
						t.Errorf("killed %v, want %v", r.fr.kills, kills)
					}
					r.tick(t, 3)
					if row := flowChainRow(t, r.rt); row.Status != string(workflow.StatusStopped) || len(openRunners(t, r.rt)) != 0 {
						t.Errorf("chain is %s (%q) with %d open starts, want it stopped with none", row.Status, row.Reason, len(openRunners(t, r.rt)))
					}
					// The step that was stopped runs again, and no other one.
					r.resume(t)
					r.ends(t, want.fr.started+len(kills))
				})
			}
		}
	}
}

// TestAStopAfterAMarkedStartEndedStartsNothing: the round that closed unseen counts, and
// is fed on by the resume; a check that ended unseen is stopped and made again.
func TestAStopAfterAMarkedStartEndedStartsNothing(t *testing.T) {
	t.Parallel()
	for flow, steps := range shortFlows {
		want := undisturbed(t, flow)
		for i, step := range steps {
			t.Run(step, func(t *testing.T) {
				t.Parallel()
				r := newFlowRun(t)
				r.dieIn(t, flow, i+1)
				again := 1
				if r.startedRound(t, i) {
					again = 0
				}
				r.end(t)()
				starts := r.fr.started
				if _, err := ChainStop(context.Background(), r.rt, "shop"); err != nil {
					t.Fatalf("ChainStop: %v", err)
				}
				if r.fr.started != starts || len(r.fr.kills) != 0 {
					t.Errorf("the stop made %d starts and killed %v, want neither", r.fr.started-starts, r.fr.kills)
				}
				r.tick(t, 3)
				if row := flowChainRow(t, r.rt); row.Status != string(workflow.StatusStopped) || len(openRunners(t, r.rt)) != 0 {
					t.Errorf("chain is %s (%q) with %d open starts, want it stopped with none", row.Status, row.Reason, len(openRunners(t, r.rt)))
				}
				r.resume(t)
				r.ends(t, want.fr.started+again)
			})
		}
	}
}

// TestAStopKeepsTheVerdictOfAMarkedCheck: a run that has its verdict on record is not made
// again for the stop.
func TestAStopKeepsTheVerdictOfAMarkedCheck(t *testing.T) {
	t.Parallel()
	want := undisturbed(t, cleanupFlow)
	r := newFlowRun(t)
	r.dieIn(t, cleanupFlow, 3)
	r.end(t)
	row := loadChainCheck(t, r.rt, 2)
	if row.Log != r.fr.specs[2].LogPath {
		t.Fatalf("run 2 writes to %s, want the check that was started last", row.Log)
	}
	row.Result = "pass"
	if err := r.rt.Store.WithLock(func(tx *store.Tx) error { return tx.ChainCheckPut("shop", row) }); err != nil {
		t.Fatal(err)
	}
	if _, err := ChainStop(context.Background(), r.rt, "shop"); err != nil {
		t.Fatalf("ChainStop: %v", err)
	}
	if r.fr.started != 3 || len(r.fr.kills) != 0 {
		t.Errorf("%d starts, killed %v; want the stop to make and end nothing", r.fr.started, r.fr.kills)
	}
	r.resume(t)
	r.ends(t, want.fr.started)
}

// startedRound reports whether start number i, counted from zero, was a member's round.
func (r *flowRun) startedRound(t *testing.T, i int) bool {
	t.Helper()
	members, err := r.rt.Store.ChainMembers("shop")
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(members, func(m db.ChainMemberRow) bool {
		b := chainBinding(t, r.rt, m.Binding)
		return r.rt.Store.StreamPath(b.Name, b.Round) == r.fr.specs[i].LogPath
	})
}

// TestADeathInAResumeLosesNothing: a resume commits the chain's state before it starts.
func TestADeathInAResumeLosesNothing(t *testing.T) {
	t.Parallel()
	for flow, steps := range shortFlows {
		for i, step := range steps {
			for how, left := range unseen {
				t.Run(step+", "+how, func(t *testing.T) {
					t.Parallel()
					want, r := stoppedIn(t, flow, i+1), stoppedIn(t, flow, i+1)
					want.resume(t)
					r.fr.diesAt = r.fr.started + 1
					survive(func() { r.resume(t) })
					if want.fr.started != i+2 || r.fr.started != i+2 {
						t.Fatalf("%d and %d starts, want each resume to make number %d", want.fr.started, r.fr.started, i+2)
					}
					want.until(t, "", -1)
					left(t, r)
					r.finished(t, want)
				})
			}
		}
	}
}

// TestADeathInTheRetryOfACheck: a run without a verdict is held, and the run in its place
// is the chain's as the first one was.
func TestADeathInTheRetryOfACheck(t *testing.T) {
	t.Parallel()
	for name, hold := range map[string]func(*testing.T, *flowRun){
		"out of time": func(_ *testing.T, r *flowRun) {
			late := 2 * r.rt.Policy.GateTimeout()
			r.clock.Advance(late)
			// The fake runner takes the time of a start from its pid.
			r.fr.nextPID += int(late / time.Second)
		},
		"a restart": func(_ *testing.T, r *flowRun) {
			last := r.fr.handles[len(r.fr.handles)-1]
			r.fr.script(last.PID, false)
			r.rt.StartedAt, r.rt.Watched = last.StartedAt.Add(time.Minute), NewWatched()
			r.d = NewDaemon(r.rt, time.Second)
		},
	} {
		for how, left := range unseen {
			t.Run(name+", "+how, func(t *testing.T) {
				t.Parallel()
				var runs [2]*flowRun
				for n := range runs {
					r := newFlowRun(t)
					runs[n] = r
					r.until(t, flowCheckWorkflow, 2)()
					r.tick(t, 1)
					hold(t, r)
					if n == 1 {
						r.fr.diesAt = 3
					}
					survive(func() { tickChainChecks(context.Background(), r.rt) })
					if r.fr.started != 3 {
						t.Fatalf("%d starts, want the check made again", r.fr.started)
					}
					r.fr.kills = nil
				}
				want, r := runs[0], runs[1]
				want.until(t, "", -1)
				left(t, r)
				tickChainChecks(context.Background(), r.rt)
				r.finished(t, want)
			})
		}
	}
}

// TestACheckThatClosedUnseenStillMovesItsChain: the run is saved with its result before the
// chain hears of it.
func TestACheckThatClosedUnseenStillMovesItsChain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		result, note string
		want         workflow.Status
		reason       string
	}{
		"green":       {"pass", "", workflow.StatusDone, ""},
		"red":         {"fail", "", workflow.StatusHalted, "red"},
		"stopped":     {chainCheckStopped, "", workflow.StatusStopped, ""},
		"a full disk": {"fail", "environment: disk full", workflow.StatusHalted, "disk full"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFlowRun(t)
			r.until(t, flowCheckWorkflow, 2)()
			_, row := flowCheckRun(t, r.rt, "shop")
			row.Result, row.Note = tc.result, tc.note
			if err := r.rt.Store.WithLock(func(tx *store.Tx) error { return tx.ChainCheckPut("shop", row) }); err != nil {
				t.Fatal(err)
			}
			r.tick(t, 1)
			if c := flowChainRow(t, r.rt); c.Status != string(tc.want) || !strings.Contains(c.Reason, tc.reason) || strings.HasPrefix(c.Reason, "red") != (name == "red") {
				t.Errorf("chain is %s (%q), want it %s for %q", c.Status, c.Reason, tc.want, tc.reason)
			}
		})
	}
}

// TestARepeatedRedThatClosedUnseenBuysNoRepair: the flow leaves a red that repeats itself
// for another check.
func TestARepeatedRedThatClosedUnseenBuysNoRepair(t *testing.T) {
	t.Parallel()
	r := newFlowRun(t)
	r.until(t, checkAfterRedFlow, 4)()
	_, row := flowCheckRun(t, r.rt, "shop")
	writeTestFile(t, row.Log, "what it printed\n")
	row.Result = "fail"
	if err := r.rt.Store.WithLock(func(tx *store.Tx) error { return tx.ChainCheckPut("shop", row) }); err != nil {
		t.Fatal(err)
	}
	r.tick(t, 1)
	if _, next := flowCheckRun(t, r.rt, "shop"); next.Step != "check" {
		t.Errorf("%s runs, want the check that follows a repeated red", next.Step)
	}
}

// TestAKeptCloseWaitsForItsBinding: a relevo that died before the binding left the round
// has not closed it, so the round still closes, and that moves the chain.
func TestAKeptCloseWaitsForItsBinding(t *testing.T) {
	t.Parallel()
	want := undisturbed(t, everyStepFlow)
	r := newFlowRun(t)
	r.until(t, everyStepFlow, 1)()
	chainSetWorkflowState(t, r.rt, func(st *workflow.State) {
		st.Closed = &workflow.Event{Kind: workflow.EventStepClosed, Step: "build", Member: "builder", Round: 1, Status: "done"}
		st.Starting = &workflow.Awaiting{Step: "polish", Member: "builder", Round: 2}
	})
	r.tick(t, 2)
	if row := flowChainRow(t, r.rt); r.fr.started != 1 {
		t.Errorf("chain is at %s after %d starts, want it to wait for the round", row.Step, r.fr.started)
	}
	r.finished(t, want)
}

// TestADeathInAServedChainRecordsTheClosedRound: the owner pulls a round only once it is
// recorded, which the close does after it has moved the chain.
func TestADeathInAServedChainRecordsTheClosedRound(t *testing.T) {
	t.Parallel()
	r := newFlowRun(t)
	r.rt.CloseServedRound = func(_ context.Context, _ Runtime, b store.Binding) store.Binding {
		b.Serve.ClosedRound = b.Round - 1
		return b
	}
	r.d = NewDaemon(r.rt, time.Second)
	act := r.until(t, flowReviewWorkflow, 2)
	b := chainBinding(t, r.rt, "shop")
	b.Serve = &store.ServeFacts{}
	if err := r.rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	r.fr.diesAt = 2
	survive(act)
	if got := chainBinding(t, r.rt, "shop"); got.Round != 2 || got.Serve.ClosedRound != 0 {
		t.Fatalf("round %d with %d recorded, want the close cut off before it recorded round 1", got.Round, got.Serve.ClosedRound)
	}
	r.tick(t, 1)
	if got := chainBinding(t, r.rt, "shop"); got.Serve.ClosedRound != 1 {
		t.Errorf("round %d is recorded as closed, want 1", got.Serve.ClosedRound)
	}
}

// TestAChainWithoutAnEngineStateIsLeftToItsVerbs: there is nothing to go on from, and
// neither the sweep nor a stop fails for it.
func TestAChainWithoutAnEngineStateIsLeftToItsVerbs(t *testing.T) {
	t.Parallel()
	r := newFlowRun(t)
	startFlowChain(t, r.rt, flowCheckWorkflow)
	if err := r.rt.Store.WithLock(func(tx *store.Tx) error {
		c, err := tx.Chain("shop")
		if err != nil {
			return err
		}
		c.StateJSON = nil
		if err := tx.ChainPut(c); err != nil {
			return err
		}
		if err := chainRecover(context.Background(), r.rt, tx, c); err != nil {
			t.Errorf("chainRecover: %v", err)
		}
		if _, err := chainTakeMarked(context.Background(), r.rt, tx, c); err != nil {
			t.Errorf("chainTakeMarked: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestNoStartIsMarkedOnceItsChainAwaitsIt: the mark stands for a start that nothing else
// tells of, so one that stays would have a later resume take an old round.
func TestNoStartIsMarkedOnceItsChainAwaitsIt(t *testing.T) {
	t.Parallel()
	r := newFlowRun(t)
	for n := range everyStep {
		r.until(t, everyStepFlow, n+1)()
		st, err := chain.WorkflowState(flowChainRow(t, r.rt))
		if err != nil {
			t.Fatal(err)
		}
		if st.Starting != nil {
			t.Errorf("%s is marked as starting after its start", everyStep[n])
		}
	}
}
