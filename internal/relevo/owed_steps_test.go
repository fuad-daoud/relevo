package relevo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// owedRepair is a binding whose first round closed on a failing check that bought a repair
// round, which its relevo did not live to start: the close is saved with the mark of it.
func owedRepair(t *testing.T) (Runtime, *fakeRunner) {
	t.Helper()
	fr := newFakeRunner()
	rt, b := sentBinding(t)
	rt.Runner = fr
	b.Gate = "make check"
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	failRoundWithGate(t, rt, b, fr, "FAIL github.com/example/pkg\n")
	b = chainBinding(t, rt, "webshop")
	if b.Round != 2 || b.OwedRepair != 0 || HasPromptEntry(chainLog(t, rt, "webshop"), 2) {
		t.Fatalf("round %d owes %d, want round 2 closed with nothing owed and nothing sent", b.Round, b.OwedRepair)
	}
	b.Regate, b.OwedRepair = 1, 1
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	return rt, fr
}

// sentAs is the notes of the prompts of a round of webshop.
func sentAs(t *testing.T, rt Runtime, round int) []string {
	t.Helper()
	return sentTo(t, rt, "webshop", round)
}

func TestAnOwedRepairRoundIsSentOnce(t *testing.T) {
	t.Parallel()
	rt, _ := owedRepair(t)
	for range 3 {
		chainReconcile(t, rt, "webshop")
	}
	b := chainBinding(t, rt, "webshop")
	if notes := sentAs(t, rt, 2); len(notes) != 1 || notes[0] != "repair 1/1" || b.RepairCount != 1 || b.OwedRepair != 0 {
		t.Errorf("round 2 was sent as %q after %d repairs, owing %d; want one repair and nothing owed", notes, b.RepairCount, b.OwedRepair)
	}
}

// serveOwed makes name a binding a server holds for a client, whose last close is not
// recorded yet. The list it returns names each round as it is recorded, with "late" for one
// that was recorded only after the next round had been sent.
func serveOwed(t *testing.T, rt Runtime, name string) (Runtime, *[]string) {
	t.Helper()
	b := chainBinding(t, rt, name)
	b.Owner, b.Serve = "client1", &store.ServeFacts{}
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	recorded := &[]string{}
	rt.CloseServedRound = func(_ context.Context, rt Runtime, b store.Binding) store.Binding {
		word := fmt.Sprintf("round %d", b.Round-1)
		entries, err := rt.Store.ReadLog(b.Name)
		if err != nil || HasPromptEntry(entries, b.Round) {
			word += " late"
		}
		*recorded = append(*recorded, word)
		b.Serve.ClosedRound = b.Round - 1
		return b
	}
	return rt, recorded
}

// TestAnOwedRepairOfAServedRoundFollowsItsRecord pins that the client can collect the round
// whose check failed: once the repair round is open, nothing records the one before it.
func TestAnOwedRepairOfAServedRoundFollowsItsRecord(t *testing.T) {
	t.Parallel()
	rt, _ := owedRepair(t)
	rt, recorded := serveOwed(t, rt, "webshop")
	for range 3 {
		chainReconcile(t, rt, "webshop")
	}
	b := chainBinding(t, rt, "webshop")
	if notes := sentAs(t, rt, 2); len(notes) != 1 || notes[0] != "repair 1/1" || b.Serve.ClosedRound != 1 || !slices.Equal(*recorded, []string{"round 1"}) {
		t.Errorf("round 2 was sent as %q with %q recorded and %d the closed round; want round 1 recorded once, before one repair",
			notes, *recorded, b.Serve.ClosedRound)
	}
}

// TestWhatEndsAnOwedRepairRound pins that a person's stop, send or done between the close
// and the start of the repair round means no repair round.
func TestWhatEndsAnOwedRepairRound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, tc := range map[string]struct {
		act  func(*testing.T, Runtime)
		sent []string
	}{
		"a stop": {func(t *testing.T, rt Runtime) {
			res, err := Stop(ctx, rt, "webshop", StopOptions{})
			if err != nil || res.Action != "cancelled" || res.Round != 2 {
				t.Fatalf("Stop = %+v, %v, want the repair round 2 cancelled", res, err)
			}
			if got, want := StopText("webshop", res), "webshop round 2 stopped: the repair round its failed check bought is not sent"; got != want {
				t.Errorf("StopText = %q, want %q", got, want)
			}
		}, nil},
		"a send": {func(t *testing.T, rt Runtime) {
			if _, err := Send(ctx, rt, "webshop", writePlan(t, "do it my way"), SendOptions{}); err != nil {
				t.Fatalf("Send: %v", err)
			}
			if b := chainBinding(t, rt, "webshop"); b.OwedRepair != 0 {
				t.Errorf("the round a person sent owes the repair of round %d", b.OwedRepair)
			}
		}, []string{""}},
		"an unbind that keeps the worktree": {func(t *testing.T, rt Runtime) {
			b := chainBinding(t, rt, "webshop")
			b.Worktree = t.TempDir()
			if err := rt.Store.Save(b); err != nil {
				t.Fatal(err)
			}
			// With no git to judge it by, the worktree is kept, and with it the binding.
			if _, err := Unbind(ctx, rt, "webshop", false); !errors.Is(err, ErrWorktreeKept) {
				t.Fatalf("Unbind = %v, want the binding kept with its worktree", err)
			}
		}, nil},
		"done": {func(t *testing.T, rt Runtime) {
			if _, err := Done(ctx, rt, "webshop"); err != nil {
				t.Fatalf("Done: %v", err)
			}
			if b := chainBinding(t, rt, "webshop"); b.OwedRepair != 0 {
				t.Errorf("a done binding owes the repair of round %d", b.OwedRepair)
			}
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, _ := owedRepair(t)
			tc.act(t, rt)
			chainReconcile(t, rt, "webshop")
			b := chainBinding(t, rt, "webshop")
			if notes := sentAs(t, rt, 2); len(notes) != len(tc.sent) || len(notes) > 0 && notes[0] != tc.sent[0] || b.RepairCount != 0 || b.OwedRepair != 0 {
				t.Errorf("round 2 was sent as %q after %d repairs, owing %d; want %q", notes, b.RepairCount, b.OwedRepair, tc.sent)
			}
		})
	}
}

// TestAStopWithNothingOwedIsNothingToStop pins that the stop of an owed repair is the only
// stop of a round that has not started.
func TestAStopWithNothingOwedIsNothingToStop(t *testing.T) {
	t.Parallel()
	rt, _ := owedRepair(t)
	b := chainBinding(t, rt, "webshop")
	b.OwedRepair = 0
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	if res, err := Stop(context.Background(), rt, "webshop", StopOptions{}); !errors.Is(err, ErrNothingToStop) {
		t.Errorf("Stop = %+v, %v, want %v", res, err, ErrNothingToStop)
	}
}

// TestAnOwedRepairOfARoundThatBeganIsDropped pins that the mark gives way to a round that
// began since, whoever began it.
func TestAnOwedRepairOfARoundThatBeganIsDropped(t *testing.T) {
	t.Parallel()
	rt, _ := owedRepair(t)
	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "do it my way"), SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	b := chainBinding(t, rt, "webshop")
	b.OwedRepair = 1
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	b = chainReconcile(t, rt, "webshop")
	if notes := sentAs(t, rt, 2); len(notes) != 1 || notes[0] != "" || b.OwedRepair != 0 {
		t.Errorf("round 2 was sent as %q, owing %d; want the person's round alone and nothing owed", notes, b.OwedRepair)
	}
}

// owedChainClose is a chain whose builder's first round closed and was saved, and whose
// relevo died before the chain had a part in that close.
func owedChainClose(t *testing.T) Runtime {
	t.Helper()
	rt, fg := chainRuntime(t)
	startFlowChain(t, rt, killChainFlow)
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	// The dirty gate is what the chain asks first of the close.
	fg.onDirty = func() {
		if row, ok, err := d.LiveBinding("", "shop"); err == nil && ok && row.Round == 2 {
			fg.onDirty = nil
			panic(errRelevoDied)
		}
	}
	survive(func() { chainBuilderClose(t, rt, "shop", chainDoneBody()) })
	if b := chainBinding(t, rt, "shop"); b.Round != 2 || b.OwedChain == nil || b.OwedChain.Round != 1 {
		t.Fatalf("the builder is on round %d owing %+v, want round 1 closed and owed to its chain", b.Round, b.OwedChain)
	}
	return rt
}

// TestAChainLeftOnAClosedRoundMovesOnOnce pins that whatever looks at the chain or its
// member first moves it on by the close it missed, and only once.
func TestAChainLeftOnAClosedRoundMovesOnOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, look := range map[string]func(Runtime){
		"the sweep":          func(rt Runtime) { tickChains(ctx, rt) },
		"its member's tick":  func(rt Runtime) { chainReconcile(t, rt, "shop") },
		"the daemon's ticks": func(rt Runtime) { tickOnce(t, rt) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := owedChainClose(t)
			look(rt)
			look(rt)
			b := chainBinding(t, rt, "shop")
			sent := 0
			for _, e := range chainLog(t, rt, "shop") {
				if e.Round == 2 && e.Kind == store.KindPrompt {
					sent++
				}
			}
			st, err := chain.WorkflowState(flowChainRow(t, rt))
			if err != nil {
				t.Fatal(err)
			}
			if sent != 1 || b.OwedChain != nil || st.Awaiting.Step != "polish" || st.Awaiting.Round != 2 {
				t.Errorf("round 2 sent %d times, owing %+v, the chain awaiting %+v; want it sent once to polish and nothing owed", sent, b.OwedChain, st.Awaiting)
			}
		})
	}
}

// TestAnOwedCloseOfAServedChainFollowsItsRecord is the same for a server's chain, whose next
// step sends the same member its next round.
func TestAnOwedCloseOfAServedChainFollowsItsRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, look := range map[string]func(Runtime){
		"the sweep":          func(rt Runtime) { tickChains(ctx, rt) },
		"its member's tick":  func(rt Runtime) { chainReconcile(t, rt, "shop") },
		"the daemon's ticks": func(rt Runtime) { tickOnce(t, rt) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, recorded := serveOwed(t, owedChainClose(t), "shop")
			look(rt)
			look(rt)
			b := chainBinding(t, rt, "shop")
			if sent := sentTo(t, rt, "shop", 2); len(sent) != 1 || b.Serve.ClosedRound != 1 || !slices.Equal(*recorded, []string{"round 1"}) {
				t.Errorf("round 2 was sent %d times with %q recorded and %d the closed round; want round 1 recorded once, before round 2 is sent once",
					len(sent), *recorded, b.Serve.ClosedRound)
			}
		})
	}
}

// TestAStoppedChainIsNotMovedOnByAnOwedClose pins that a stop in between ends what the close
// owed its chain.
func TestAStoppedChainIsNotMovedOnByAnOwedClose(t *testing.T) {
	t.Parallel()
	rt := owedChainClose(t)
	if _, err := ChainStop(context.Background(), rt, "shop"); err != nil {
		t.Fatalf("ChainStop: %v", err)
	}
	tickOnce(t, rt)
	b := chainBinding(t, rt, "shop")
	if row := flowChainRow(t, rt); row.Status != string(workflow.StatusStopped) || HasPromptEntry(chainLog(t, rt, "shop"), 2) || b.OwedChain != nil {
		t.Errorf("the chain is %s with round 2 sent %t, owing %+v; want it stopped, nothing sent and nothing owed",
			row.Status, HasPromptEntry(chainLog(t, rt, "shop"), 2), b.OwedChain)
	}
	// A resume goes on from the step the chain stopped in, as after any stop.
	if _, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop"}); err != nil {
		t.Fatalf("ChainResume: %v", err)
	}
	tickOnce(t, rt)
	st, err := chain.WorkflowState(flowChainRow(t, rt))
	if err != nil {
		t.Fatal(err)
	}
	if st.Awaiting.Step != "build" || st.Awaiting.Round != 2 || len(sentTo(t, rt, "shop", 2)) != 1 {
		t.Errorf("the resumed chain awaits %+v with round 2 sent %d times, want build again on round 2 sent once", st.Awaiting, len(sentTo(t, rt, "shop", 2)))
	}
}

// TestAStopThatCancelsAMembersRepairStopsItsChain pins that the chain does not run on when
// the stop of its member had a repair round to cancel and so reports no nothing-to-stop.
func TestAStopThatCancelsAMembersRepairStopsItsChain(t *testing.T) {
	t.Parallel()
	rt := owedChainClose(t)
	b := chainBinding(t, rt, "shop")
	b.Regate, b.OwedRepair = 1, 1
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	if res, err := ChainStop(context.Background(), rt, "shop"); err != nil || res.Action != ChainStopActionStopped {
		t.Fatalf("ChainStop = %+v, %v, want the chain stopped", res, err)
	}
	for range 3 {
		tickOnce(t, rt)
	}
	b = chainBinding(t, rt, "shop")
	if row := flowChainRow(t, rt); row.Status != string(workflow.StatusStopped) || len(sentTo(t, rt, "shop", 2)) != 0 || b.OwedChain != nil || b.OwedRepair != 0 {
		t.Errorf("the chain is %s with round 2 sent %d times, owing %+v and the repair of round %d; want it stopped, nothing sent and nothing owed",
			row.Status, len(sentTo(t, rt, "shop", 2)), b.OwedChain, b.OwedRepair)
	}
}

// TestAChainStopEndsTheRoundThatBeganUnderIt pins that a stop which found no open round, and
// lost the state lock to a tick before it marked the chain stopped, ends the round that tick
// sent: a chain told as stopped has no runner left.
func TestAChainStopEndsTheRoundThatBeganUnderIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rt := owedChainClose(t)
	seen := flowChainRow(t, rt)
	if res, err := Stop(ctx, rt, "shop", StopOptions{}); !errors.Is(err, ErrNothingToStop) {
		t.Fatalf("Stop = %+v, %v, want %v while the close is owed", res, err, ErrNothingToStop)
	}
	tickOnce(t, rt)
	if entries := chainLog(t, rt, "shop"); !roundOpenIn(entries, 2) {
		t.Fatal("the tick sent no round 2, so nothing began under the stop")
	}
	res, err := chainStopNoRound(ctx, rt, seen, 1)
	if err != nil || res.Round != 2 || res.Action == ChainStopActionStopped {
		t.Errorf("the stop answers %+v, %v; want the end of round 2", res, err)
	}
	for range 3 {
		tickOnce(t, rt)
	}
	if row := flowChainRow(t, rt); row.Status != string(workflow.StatusStopped) || roundOpenIn(chainLog(t, rt, "shop"), chainBinding(t, rt, "shop").Round) {
		t.Errorf("the chain is %s with round %d open %t; want it stopped and no round open",
			row.Status, chainBinding(t, rt, "shop").Round, roundOpenIn(chainLog(t, rt, "shop"), chainBinding(t, rt, "shop").Round))
	}
}

// TestAChainStopFollowsTheChainToAnotherMember pins the same for a chain that went on to
// another member after the stop had read whom it awaits.
func TestAChainStopFollowsTheChainToAnotherMember(t *testing.T) {
	t.Parallel()
	rt, _ := chainRuntime(t)
	startedChain(t, rt, ChainOptions{})
	seen := flowChainRow(t, rt)
	chainBuilderClose(t, rt, "shop", chainDoneBody())
	reviewer, round, ok := chain.Awaited(rt.Store, flowChainRow(t, rt))
	if !ok || reviewer == "shop" || !roundOpenIn(chainLog(t, rt, reviewer), round) {
		t.Fatalf("the chain awaits round %d of %q, want an open one of another member", round, reviewer)
	}
	if res, err := chainStopWorkflow(context.Background(), rt, seen); err != nil || res.Action == ChainStopActionStopped {
		t.Errorf("the stop answers %+v, %v; want the end of the round of %s", res, err, reviewer)
	}
	if row := flowChainRow(t, rt); row.Status != string(workflow.StatusStopped) || roundOpenIn(chainLog(t, rt, reviewer), round) {
		t.Errorf("the chain is %s with the round of %s open %t; want it stopped and the round ended",
			row.Status, reviewer, roundOpenIn(chainLog(t, rt, reviewer), round))
	}
}

// TestAChainStopTellsOfAChainThatEndedUnderIt pins that a stop claims no end it did not
// make: a chain that left running in between answers as it would have from the start.
func TestAChainStopTellsOfAChainThatEndedUnderIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rt := owedChainClose(t)
	seen := flowChainRow(t, rt)
	if _, err := ChainStop(ctx, rt, "shop"); err != nil {
		t.Fatalf("ChainStop: %v", err)
	}
	if res, err := chainStopNoRound(ctx, rt, seen, 1); !errors.Is(err, ErrNothingToStop) {
		t.Errorf("the stop answers %+v, %v; want %v", res, err, ErrNothingToStop)
	}
}

// TestAnOwedCloseOfAnotherRoundIsLeft pins what the sweep does with a close it cannot
// take: one of a round the chain does not await, of a member it does not know, or of a
// binding that is gone, moves nothing.
func TestAnOwedCloseOfAnotherRoundIsLeft(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, tc := range map[string]struct {
		awaited workflow.Awaiting
		gone    bool
	}{
		"another round":  {workflow.Awaiting{Member: "builder", Round: 7}, false},
		"another member": {workflow.Awaiting{Member: "nobody", Round: 1}, false},
		"a gone binding": {workflow.Awaiting{Member: "builder", Round: 1}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := owedChainClose(t)
			before := flowChainRow(t, rt)
			if err := rt.Store.WithLock(func(tx *store.Tx) error {
				if tc.gone {
					if err := tx.Delete("shop"); err != nil {
						return err
					}
				}
				return chainPayOwedClose(ctx, rt, tx, before, tc.awaited)
			}); err != nil {
				t.Fatalf("chainPayOwedClose: %v", err)
			}
			if after := flowChainRow(t, rt); string(after.StateJSON) != string(before.StateJSON) {
				t.Errorf("the chain moved from %s to %s", before.StateJSON, after.StateJSON)
			}
			if tc.gone {
				return
			}
			if b := chainBinding(t, rt, "shop"); b.OwedChain == nil || len(sentTo(t, rt, "shop", 2)) != 0 {
				t.Errorf("the builder owes %+v with round 2 sent %d times, want the close still owed and nothing sent", b.OwedChain, len(sentTo(t, rt, "shop", 2)))
			}
		})
	}
}

// sentTo is the notes of the prompts of a round of name.
func sentTo(t *testing.T, rt Runtime, name string, round int) []string {
	t.Helper()
	var notes []string
	for _, e := range chainLog(t, rt, name) {
		if e.Round == round && e.Direction == store.DirToBuilder && e.Kind == store.KindPrompt {
			notes = append(notes, e.Note)
		}
	}
	return notes
}

// TestAnOwedRepairThatBuysNoRoundIsCleared pins that the decision against a repair round
// ends the mark too: one left would have every tick decide again, and do nothing else.
func TestAnOwedRepairThatBuysNoRoundIsCleared(t *testing.T) {
	t.Parallel()
	rt, _ := owedRepair(t)
	b := chainBinding(t, rt, "webshop")
	b.State, b.Halt = store.StateNeedsYou, "a person is asked"
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	b = chainReconcile(t, rt, "webshop")
	if notes := sentAs(t, rt, 2); len(notes) != 0 || b.OwedRepair != 0 {
		t.Errorf("round 2 was sent as %q, owing %d; want nothing sent and nothing owed", notes, b.OwedRepair)
	}
}

// owedEnvironmentHalt is a binding without a repair budget whose first round closed on a
// check that met a full disk, and whose relevo died before it halted for it.
func owedEnvironmentHalt(t *testing.T) Runtime {
	t.Helper()
	fr := newFakeRunner()
	rt, b := sentBinding(t)
	rt.Runner = fr
	b.Gate, b.Owner, b.Serve = "make check", "client1", &store.ServeFacts{}
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	died := rt
	died.CloseServedRound = func(context.Context, Runtime, store.Binding) store.Binding { panic(errRelevoDied) }
	survive(func() { failRoundWithGate(t, died, b, fr, "go: write /tmp/x: no space left on device\n") })
	b = chainBinding(t, rt, "webshop")
	if b.Round != 2 || b.Regate != 0 || b.State != store.StateActive || b.OwedRepair != 1 {
		t.Fatalf("round %d with a budget of %d is %s owing %d, want round 1 closed, no budget and its halt owed", b.Round, b.Regate, b.State, b.OwedRepair)
	}
	return rt
}

// TestAnOwedEnvironmentHaltIsMade pins that a person is asked about a check the machine
// failed also after a death, and that a stop in between has no repair round to cancel.
func TestAnOwedEnvironmentHaltIsMade(t *testing.T) {
	t.Parallel()
	for name, stop := range map[string]bool{"left alone": false, "after a stop": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := owedEnvironmentHalt(t)
			if stop {
				if res, err := Stop(context.Background(), rt, "webshop", StopOptions{}); !errors.Is(err, ErrNothingToStop) {
					t.Errorf("Stop = %+v, %v, want %v", res, err, ErrNothingToStop)
				}
			}
			chainReconcile(t, rt, "webshop")
			b := chainReconcile(t, rt, "webshop")
			if b.State != store.StateNeedsYou || !strings.Contains(b.Halt, "disk full") || b.OwedRepair != 0 || len(sentAs(t, rt, 2)) != 0 {
				t.Errorf("webshop is %s (%q) owing %d with round 2 sent %d times, want it halted for the full disk and nothing owed or sent",
					b.State, b.Halt, b.OwedRepair, len(sentAs(t, rt, 2)))
			}
		})
	}
}

// TestWhatACloseOwesForItsCheck pins which checks are owed something after the close: one
// that the machine failed is owed its halt without a repair budget, and also when it was
// refused a start and so never failed.
func TestWhatACloseOwesForItsCheck(t *testing.T) {
	t.Parallel()
	const env = "environment: disk full"
	for name, tc := range map[string]struct {
		gate   *store.GateRecord
		regate int
		mode   store.Mode
		want   int
	}{
		"no check":                    {nil, 1, "", 0},
		"passed":                      {&store.GateRecord{Result: "pass"}, 1, "", 0},
		"failed with a budget":        {&store.GateRecord{Result: "fail"}, 1, "", 3},
		"failed without a budget":     {&store.GateRecord{Result: "fail"}, 0, "", 0},
		"an error of its own":         {&store.GateRecord{Result: "error", Note: "no runner"}, 1, "", 0},
		"failed by the machine":       {&store.GateRecord{Result: "fail", Note: env}, 0, "", 3},
		"refused by the machine":      {&store.GateRecord{Result: "error", Note: env}, 0, "", 3},
		"failed by a server's":        {&store.GateRecord{Result: "fail", Note: env}, 1, store.ModeRemote, 0},
		"failed there, with a budget": {&store.GateRecord{Result: "fail"}, 1, store.ModeRemote, 0},
	} {
		b := store.Binding{Round: 3, Regate: tc.regate, Builder: store.Endpoint{Mode: tc.mode}}
		if got := oweCloseSteps(b, b, tc.gate, &queueReportState{closedRound: 3}); got.OwedRepair != tc.want {
			t.Errorf("%s: the close owes %d, want %d", name, got.OwedRepair, tc.want)
		}
	}
}

// TestACollectedRoundOwesNoRepairHere pins that the machine that collects a round leaves
// what a failed check of it leads to, a repair round or a halt, to the server that ran it.
func TestACollectedRoundOwesNoRepairHere(t *testing.T) {
	t.Parallel()
	fr := &fakeRemote{}
	rt, _ := remoteStopFixture(t, fr)
	fr.getBindingResp = remote.BindingView{Round: 2, RoundState: remote.RoundClosed, ClosedRound: 1, GateResult: "fail", ReportOutcome: "done"}
	fr.roundFileFunc = func(context.Context, string, string, int, string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("the round's file\n")), nil
	}
	b := chainBinding(t, rt, "api")
	b.Gate, b.Regate = "make check", 1
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	b = chainReconcile(t, rt, "api")
	if rec := gateRecordFor(t, rt, "api", 1); b.Round != 2 || rec == nil || rec.Result != "fail" {
		t.Fatalf("round %d with the check of round 1 %+v, want round 1 collected with its check failed", b.Round, rec)
	}
	if b.OwedRepair != 0 {
		t.Errorf("this machine owes the repair of round %d, want it left to the server", b.OwedRepair)
	}
	b = chainReconcile(t, rt, "api")
	if sent := sentTo(t, rt, "api", 2); len(sent) != 0 || b.RepairCount != 0 || b.State != store.StateActive {
		t.Errorf("round 2 was sent here as %q after %d repairs and api is %s, want nothing sent and it active", sent, b.RepairCount, b.State)
	}
}
