package relevo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// memberDeaths are the starts of a member's process that a chain makes or waits for: the
// first round of a reader, the second one of the builder, and another process for the round
// that the chain awaits. Each is the last start of its run when the relevo dies.
var memberDeaths = map[string]struct {
	member string
	round  int
	// starts is how many processes the chain has had at its end when a human lets go of
	// the start: it is made once more, and so is nothing else.
	starts int
	die    func(*testing.T, *flowRun)
}{
	"a reader": {"shop-assistant", 1, 5, func(t *testing.T, r *flowRun) {
		r.dieIn(t, sameMemberFlow, 3)
	}},
	"the builder": {"shop", 2, 5, func(t *testing.T, r *flowRun) {
		r.dieIn(t, sameMemberFlow, 2)
	}},
	"the awaited round again": {"shop", 2, 6, func(t *testing.T, r *flowRun) {
		r.until(t, sameMemberFlow, 2)()
		r.tick(t, 1)
		last := r.fr.handles[len(r.fr.handles)-1]
		r.fr.script(last.PID, false)
		r.rt.StartedAt, r.rt.Watched = last.StartedAt.Add(time.Minute), NewWatched()
		r.d = NewDaemon(r.rt, time.Second)
		r.fr.diesAt = 3
		survive(func() { chainReconcile(t, r.rt, "shop") })
		if r.fr.started != 3 {
			t.Fatalf("%d starts, want the round to have got another process", r.fr.started)
		}
	}},
}

// dieInMember leaves a chain whose relevo died in such a start, where nobody can tell
// whether the process runs.
func dieInMember(t *testing.T, how string) *flowRun {
	t.Helper()
	r := newFlowRun(t)
	memberDeaths[how].die(t, r)
	r.fr.findErr = spawn.ErrRunnerUnknown
	return r
}

// haltedForMember asserts that the chain waits for a human with the verbs that release the
// start, that its member says nothing of its own, and that the process is left alone.
func (r *flowRun) haltedForMember(t *testing.T, how string) {
	t.Helper()
	d := memberDeaths[how]
	row := flowChainRow(t, r.rt)
	for _, want := range []string{fmt.Sprintf("the runner of round %d of %s", d.round, d.member), "relevo chain --resume --name shop", "relevo done shop"} {
		if row.Status != string(workflow.StatusHalted) || !strings.Contains(row.Reason, want) {
			t.Errorf("chain is %s for %q, want it halted with %q", row.Status, row.Reason, want)
		}
	}
	if strings.Contains(row.Reason, "unbind") {
		t.Errorf("the reason %q names a verb that breaks the chain", row.Reason)
	}
	if b := chainBinding(t, r.rt, d.member); b.State != store.StateActive || b.Halt != "" {
		t.Errorf("%s is %s for %q, want its chain to speak for it", d.member, b.State, b.Halt)
	}
	last := len(r.fr.handles) - 1
	if r.fr.started != r.fr.diesAt || slices.Contains(r.fr.kills, r.fr.handles[last]) {
		t.Errorf("%d starts, killed %v; want the process left alone", r.fr.started, r.fr.kills)
	}
	if strings.Contains(recorded(t, r.rt)+row.Reason, string(r.fr.specs[last].Token)) {
		t.Error("the token is on record outside the private file")
	}
}

// TestAnUnsettledMemberHaltsItsChainUntilAHumanSaysSo follows the advice of the halt to the
// end for a resume.
func TestAnUnsettledMemberHaltsItsChainUntilAHumanSaysSo(t *testing.T) {
	t.Parallel()
	for how, d := range memberDeaths {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := dieInMember(t, how)
			r.tick(t, 3)
			r.haltedForMember(t, how)
			writes := dbtest.CountWrites(t, r.rt.Store.StoresDir())
			for range 3 {
				r.clock.Advance(40 * time.Second)
				r.tick(t, 1)
			}
			if rows := writes.Rows(t); len(rows) != 0 {
				t.Errorf("ticks that wait changed %v", rows)
			}
			for verb, err := range map[string]error{
				"send": second(Send(context.Background(), r.rt, d.member, writePlan(t, "more"), SendOptions{})),
				"stop": second(Stop(context.Background(), r.rt, d.member, StopOptions{})),
				"done": second(Done(context.Background(), r.rt, d.member)),
			} {
				if !errors.Is(err, ErrChainUnsettled) || !strings.Contains(err.Error(), "relevo chain --resume --name shop") {
					t.Errorf("%s = %v, want it refused with the chain's verbs", verb, err)
				}
			}

			if _, err := ChainResume(context.Background(), r.rt, ResumeOptions{Name: "shop"}); err != nil {
				t.Fatalf("ChainResume: %v", err)
			}
			if n := len(openRunners(t, r.rt)); n != 0 {
				t.Errorf("%d starts are open after the human's word", n)
			}
			r.ends(t, d.starts)
		})
	}
}

// ends drives the chain on and asserts that it is done after so many starts.
func (r *flowRun) ends(t *testing.T, starts int) {
	t.Helper()
	r.fr.findErr = nil
	r.until(t, "", -1)
	if row := flowChainRow(t, r.rt); row.Status != string(workflow.StatusDone) || r.fr.started != starts || len(openRunners(t, r.rt)) != 0 {
		t.Errorf("chain is %s (%q) after %d starts with %d open, want it done after %d",
			row.Status, row.Reason, r.fr.started, len(openRunners(t, r.rt)), starts)
	}
}

func second[T any](_ T, err error) error { return err }

// TestAMemberFoundLaterGoesOnWithAResume: it is the round the chain was starting, so it is
// not sent again.
func TestAMemberFoundLaterGoesOnWithAResume(t *testing.T) {
	t.Parallel()
	for how, d := range memberDeaths {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := dieInMember(t, how)
			r.tick(t, 2)
			r.haltedForMember(t, how)
			r.fr.findErr = nil
			r.clock.Advance(time.Minute)
			r.tick(t, 2)
			r.haltedForMember(t, how)
			if b := chainBinding(t, r.rt, d.member); handleOf(b.Builder) != r.fr.handles[len(r.fr.handles)-1] || b.Round != d.round {
				t.Errorf("%s names process %d in round %d, want the one that was found", d.member, b.Builder.PID, b.Round)
			}
			if _, err := ChainResume(context.Background(), r.rt, ResumeOptions{Name: "shop"}); err != nil {
				t.Fatalf("ChainResume: %v", err)
			}
			r.ends(t, d.starts-1)
		})
	}
}

// TestAMemberFoundLaterMayEndBeforeTheResume covers what happens to the round that was
// found while its chain waits for the human: it closes, which counts, or it is stopped,
// and then it is sent again.
func TestAMemberFoundLaterMayEndBeforeTheResume(t *testing.T) {
	t.Parallel()
	for how, d := range memberDeaths {
		for _, stopped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, stopped %t", how, stopped), func(t *testing.T) {
				t.Parallel()
				r := dieInMember(t, how)
				r.tick(t, 2)
				r.haltedForMember(t, how)
				r.fr.findErr = nil
				r.clock.Advance(time.Minute)
				r.tick(t, 1)
				found, starts := r.fr.handles[len(r.fr.handles)-1], d.starts-1
				if stopped {
					starts++
					if res, err := ChainStop(context.Background(), r.rt, "shop"); err != nil || res.Round != d.round {
						t.Fatalf("ChainStop = %+v, %v, want round %d stopped", res, err, d.round)
					}
				} else {
					r.end(t)()
				}
				if killed := slices.Contains(r.fr.kills, found); killed != stopped {
					t.Errorf("killed %v, want %v in it to be %t", r.fr.kills, found, stopped)
				}
				r.tick(t, 2)
				if b := chainBinding(t, r.rt, d.member); b.Round != d.round+1 || flowChainRow(t, r.rt).Status != string(workflow.StatusHalted) {
					t.Errorf("%s is in round %d of a chain that is %s, want it in %d of one that waits", d.member, b.Round, flowChainRow(t, r.rt).Status, d.round+1)
				}
				if _, err := ChainResume(context.Background(), r.rt, ResumeOptions{Name: "shop"}); err != nil {
					t.Fatalf("ChainResume: %v", err)
				}
				r.ends(t, starts)
			})
		}
	}
}

// TestAFoundRoundWithoutAReportStillMovesItsChain: such a close is an answer too, and no
// other one comes.
func TestAFoundRoundWithoutAReportStillMovesItsChain(t *testing.T) {
	t.Parallel()
	r := dieInMember(t, "the builder")
	r.tick(t, 1)
	r.fr.findErr = nil
	r.clock.Advance(time.Minute)
	r.tick(t, 1)
	r.fr.script(r.fr.handles[len(r.fr.handles)-1].PID, false)
	touch(t, r.rt.Store.DonePath("shop", 2))
	chainReconcile(t, r.rt, "shop")
	if err := second(ChainResume(context.Background(), r.rt, ResumeOptions{Name: "shop"})); !errors.Is(err, ErrChainStillHalted) {
		t.Errorf("ChainResume = %v, want it to tell that the chain halts again", err)
	}
	if row := flowChainRow(t, r.rt); row.Status != string(workflow.StatusHalted) || !strings.Contains(row.Reason, "builder halted on plan 1") {
		t.Errorf("chain is %s (%q), want it halted for what the round left", row.Status, row.Reason)
	}
}

// TestAHumanIsToldOfOneUnsettledStartAfterTheOther: the word on the first says nothing of
// the second.
func TestAHumanIsToldOfOneUnsettledStartAfterTheOther(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		verb func(*flowRun) error
		want error
		// starts is how many processes the chain has had at its end.
		starts int
	}{
		"resume": {func(r *flowRun) error {
			return second(ChainResume(context.Background(), r.rt, ResumeOptions{Name: "shop"}))
		}, ErrChainStillHalted, 5},
		"done": {func(r *flowRun) error {
			return second(ChainDone(context.Background(), r.rt, "shop"))
		}, ErrChainUnsettled, 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := dieInMember(t, "a reader")
			r.tick(t, 1)
			// The builder has moved on since this one, and left a report: there is no
			// round to close from it any more.
			now := chainBinding(t, r.rt, "shop")
			old := now
			old.Round--
			writeTestFile(t, r.rt.Store.ReportPath("shop", old.Round), chainDoneBody())
			r.unsettle(t, old)
			if err := r.rt.Store.Save(now); err != nil {
				t.Fatal(err)
			}
			var told []string
			for range 2 {
				if err := tc.verb(r); !errors.Is(err, tc.want) {
					t.Fatalf("%s = %v, want it to tell of a start first", name, err)
				}
				told = append(told, flowChainRow(t, r.rt).Reason)
			}
			if !strings.Contains(told[0], "of round 2 of shop,") || !strings.Contains(told[1], "of round 1 of shop-assistant,") {
				t.Errorf("told %q, want both starts", told)
			}
			if err := tc.verb(r); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			r.ends(t, tc.starts)
		})
	}
}

// unsettle leaves a start of b's round that nobody can tell about, and the binding as b.
func (r *flowRun) unsettle(t *testing.T, b store.Binding) {
	t.Helper()
	r.fr.findErr = spawn.ErrRunnerUnknown
	if err := r.rt.Store.WithLock(func(tx *store.Tx) error {
		if err := tx.Save(b); err != nil {
			return err
		}
		_, err := tx.RunnerStarting(store.RunnerStart{Part: store.PartRound, Binding: &b, Token: "0123456789abcdef", At: r.clock.Now()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// TestAnUnsettledMemberThatLeftItsReportIsNotSentAgain: the files tell that it ran, though
// nobody can tell whether it runs.
func TestAnUnsettledMemberThatLeftItsReportIsNotSentAgain(t *testing.T) {
	t.Parallel()
	for how, d := range memberDeaths {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := dieInMember(t, how)
			r.tick(t, 2)
			r.haltedForMember(t, how)
			r.end(t)
			if _, err := ChainResume(context.Background(), r.rt, ResumeOptions{Name: "shop"}); err != nil {
				t.Fatalf("ChainResume: %v", err)
			}
			r.ends(t, d.starts-1)
		})
	}
}

func TestDoneClosesAChainWithAnUnsettledMember(t *testing.T) {
	t.Parallel()
	for how, d := range memberDeaths {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := dieInMember(t, how)
			r.tick(t, 1)
			r.haltedForMember(t, how)
			if _, err := ChainDone(context.Background(), r.rt, "shop"); err != nil {
				t.Fatalf("ChainDone: %v", err)
			}
			r.tick(t, 2)
			if row := flowChainRow(t, r.rt); row.Status != string(workflow.StatusDone) || len(openRunners(t, r.rt)) != 0 {
				t.Errorf("chain is %s with %d open starts, want it done with none", row.Status, len(openRunners(t, r.rt)))
			}
			if b := chainBinding(t, r.rt, d.member); b.State != store.StateDone {
				t.Errorf("%s is %s, want it done with its chain", d.member, b.State)
			}
		})
	}
}

// TestNoVerbLetsGoOfAMemberItHasNotNamed covers a chain that no tick has halted yet, or
// that ended for another reason. A tick tells of the start as well then.
func TestNoVerbLetsGoOfAMemberItHasNotNamed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status workflow.Status
		verb   func(*flowRun) error
		want   error
	}{
		"stop": {workflow.StatusRunning, func(r *flowRun) error {
			return second(ChainStop(context.Background(), r.rt, "shop"))
		}, ErrChainUnsettled},
		"done": {workflow.StatusStopped, func(r *flowRun) error {
			return second(ChainDone(context.Background(), r.rt, "shop"))
		}, ErrChainUnsettled},
		"resume": {workflow.StatusHalted, func(r *flowRun) error {
			return second(ChainResume(context.Background(), r.rt, ResumeOptions{Name: "shop"}))
		}, ErrChainStillHalted},
		"a tick": {workflow.StatusHalted, func(r *flowRun) error { return r.d.Tick(context.Background()) }, nil},
	} {
		for _, how := range []string{"a reader", "the awaited round again"} {
			t.Run(name+" for "+how, func(t *testing.T) {
				t.Parallel()
				r := dieInMember(t, how)
				if tc.status != workflow.StatusRunning {
					chainSetEnded(t, r.rt, tc.status)
				}
				if err := tc.verb(r); !errors.Is(err, tc.want) {
					t.Errorf("%s = %v, want %v", name, err, tc.want)
				}
				r.haltedForMember(t, how)
				if len(openRunners(t, r.rt)) != 1 {
					t.Error("the start was let go")
				}
				if _, err := ChainResume(context.Background(), r.rt, ResumeOptions{Name: "shop"}); err != nil {
					t.Fatalf("ChainResume: %v", err)
				}
				r.ends(t, memberDeaths[how].starts)
			})
		}
	}
}
