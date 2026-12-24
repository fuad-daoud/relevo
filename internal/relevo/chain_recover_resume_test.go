package relevo

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

func (r *flowRun) resume(t *testing.T) {
	t.Helper()
	if _, err := ChainResume(context.Background(), r.rt, ResumeOptions{Name: "shop"}); err != nil {
		t.Fatalf("ChainResume: %v", err)
	}
}

// stoppedIn is a chain that a human has stopped in the step that start number n is for.
func stoppedIn(t *testing.T, flow string, n int) *flowRun {
	t.Helper()
	r := newFlowRun(t)
	r.until(t, flow, n)()
	r.tick(t, 1)
	if _, err := ChainStop(context.Background(), r.rt, "shop"); err != nil {
		t.Fatalf("ChainStop: %v", err)
	}
	r.fr.kills = nil
	return r
}

// TestADeathBetweenAnyTwoWritesOfAResumeLosesNothing: a chain that is still stopped after
// the death is resumed once more, as a human would.
func TestADeathBetweenAnyTwoWritesOfAResumeLosesNothing(t *testing.T) {
	t.Parallel()
	for step, flow := range map[string]string{"a round": sameMemberFlow, "a check": flowCheckWorkflow} {
		want := stoppedIn(t, flow, 2)
		want.resume(t)
		want.until(t, "", -1)
		running := 0
		for n := 1; ; n++ {
			r := stoppedIn(t, flow, 2)
			if !r.diesAtPoint(n, func() { r.resume(t) }) {
				break
			}
			if flowChainRow(t, r.rt).Status == string(workflow.StatusRunning) {
				running++
			} else {
				r.resume(t)
			}
			t.Run(fmt.Sprintf("%s, %d", step, n), func(t *testing.T) {
				t.Parallel()
				r.finished(t, want)
			})
		}
		if running == 0 {
			t.Errorf("no resume of %s died after it had set the chain running", step)
		}
	}
}

// TestARoundAResumeWasStartingGetsTheSamePrompt: a resume hands over what the member was
// given before, and the step's seed may not be that any more.
func TestARoundAResumeWasStartingGetsTheSamePrompt(t *testing.T) {
	t.Parallel()
	r := stoppedIn(t, sameMemberFlow, 2)
	const given = "polish it as it was asked then"
	writeTestFile(t, r.rt.Store.PromptPath("shop", 2), given)
	r.fr.diesAt = r.fr.started + 1
	survive(func() { r.resume(t) })
	r.forget()
	r.tick(t, 2)
	body, err := r.rt.Store.ReadFile(r.rt.Store.PromptPath("shop", 3))
	if err != nil || !strings.Contains(string(body), given) || r.fr.started != 3 {
		t.Errorf("after %d starts the prompt is %q (%v), want %q", r.fr.started, body, err, given)
	}
}

// TestAResumeOfAnUnsettledStepKeepsTheChainsCounts: the chain halted between two steps and
// not on one, so what its arms have spent is not given back.
func TestAResumeOfAnUnsettledStepKeepsTheChainsCounts(t *testing.T) {
	t.Parallel()
	whole := undisturbed(t, everyStepFlow)
	want := whole.visits(t)
	for i, step := range everyStep {
		if i == 0 {
			continue
		}
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			r := newFlowRun(t)
			r.dieIn(t, everyStepFlow, i+1)
			r.fr.findErr = spawn.ErrRunnerUnknown
			r.tick(t, 2)
			if row := flowChainRow(t, r.rt); row.Status != string(workflow.StatusHalted) {
				t.Fatalf("chain is %s, want it halted", row.Status)
			}
			r.resume(t)
			r.ends(t, whole.fr.started+1)
			if got := r.visits(t); got != want {
				t.Errorf("the steps count %s, want %s", got, want)
			}
		})
	}
}

// visits is how often the chain has entered each of its steps.
func (r *flowRun) visits(t *testing.T) string {
	t.Helper()
	st, err := chain.WorkflowState(flowChainRow(t, r.rt))
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(st.Visits)
}

// TestACloseBesideAnUnsettledStartCountsOnce: the step it leads to is not started then, and
// the resume enters it for the first time.
func TestACloseBesideAnUnsettledStartCountsOnce(t *testing.T) {
	t.Parallel()
	whole := undisturbed(t, everyStepFlow)
	r := newFlowRun(t)
	act := r.until(t, everyStepFlow, slices.Index(everyStep, "check again")+1)
	r.unsettle(t, chainBinding(t, r.rt, "shop-assistant"))
	act()
	if row := flowChainRow(t, r.rt); row.Status != string(workflow.StatusHalted) || !strings.Contains(row.Reason, "of shop-assistant,") {
		t.Fatalf("chain is %s (%q), want it halted for the assistant's start", row.Status, row.Reason)
	}
	r.resume(t)
	r.ends(t, whole.fr.started)
	if got, want := r.visits(t), whole.visits(t); got != want {
		t.Errorf("the steps count %s, want %s", got, want)
	}
}

// TestAResumeDoesNotTakeAStopForTheClose: a stop may be on the chain's row when the chain
// halts for something else, and the resume is the human who wants the step after all.
func TestAResumeDoesNotTakeAStopForTheClose(t *testing.T) {
	t.Parallel()
	r := stoppedIn(t, sameMemberFlow, 2)
	chainSetWorkflowState(t, r.rt, func(st *workflow.State) {
		st.Closed = &workflow.Event{Kind: workflow.EventStopped, Step: "polish", Member: "builder", Round: 2}
	})
	r.resume(t)
	r.ends(t, 5)
}

// TestAResumeTakesAFoundRoundThatHasJustEnded: what the round left counts, and the resume
// must not end it as it ends one whose process died for good.
func TestAResumeTakesAFoundRoundThatHasJustEnded(t *testing.T) {
	t.Parallel()
	for how, d := range memberDeaths {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := dieInMember(t, how)
			r.tick(t, 2)
			r.fr.findErr = nil
			r.clock.Advance(time.Minute)
			if err := r.rt.Store.SettleRunners(); err != nil {
				t.Fatal(err)
			}
			r.end(t)
			r.resume(t)
			r.ends(t, d.starts-1)
		})
	}
}
