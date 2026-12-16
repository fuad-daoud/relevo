package relevo

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/housekeep"
	"github.com/fuad-daoud/relevo/internal/store"
)

// giveMember makes another machine the writer of one chain member.
func giveMember(t *testing.T, rt Runtime, name, kind string) {
	t.Helper()
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatalf("DB: %v", err)
	}
	giveAway(t, d, name, kind)
}

func requireChainStatus(t *testing.T, rt Runtime, name string, want chain.Status) db.ChainRow {
	t.Helper()
	row := chainStoredRow(t, rt, name)
	if row.Status != string(want) {
		t.Fatalf("chain %s = %q (%s), want %s", name, row.Status, row.Reason, want)
	}
	return row
}

// TestAStoppedChainWithAGivenAwayMemberIsDone pins that a member another machine
// writes does not hold a chain open: its other members are released, the row is
// closed, and the verb can be run again.
func TestAStoppedChainWithAGivenAwayMemberIsDone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, kind := range []string{db.LeftHandover, db.LeftTakeover} {
		for _, member := range []string{"shop", "shop-rev"} {
			for _, unbindFirst := range []bool{false, true} {
				name := kind + " of " + member
				if unbindFirst {
					name += ", unbound first"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					rt, _ := chainRuntime(t)
					stoppedChain(t, rt, ChainOptions{})
					giveMember(t, rt, member, kind)
					if unbindFirst {
						if _, err := UnbindWith(ctx, rt, member, false, false); err != nil {
							t.Fatalf("unbind: %v", err)
						}
					}
					for run := 1; run <= 2; run++ {
						res, err := ChainDone(ctx, rt, "shop")
						if err != nil || res.WrittenBy != "" {
							t.Fatalf("ChainDone run %d = %+v, %v, want the chain's own close", run, res, err)
						}
						requireChainStatus(t, rt, "shop", chain.StatusDone)
					}
					for _, other := range []string{"shop", "shop-rev", "shop-plan"} {
						if other == member {
							continue
						}
						if b := chainBinding(t, rt, other); b.State != store.StateDone {
							t.Errorf("member %s state = %q, want done", other, b.State)
						}
					}
					if rep, err := Status(ctx, rt); err != nil || len(rep.HandedOver) != 0 {
						t.Errorf("Status = %+v, %v, want no given-away row left", rep.HandedOver, err)
					}
				})
			}
		}
	}
}

// TestADoneChainWithAGivenAwayMemberSweepsClean covers the sweep over a chain
// that ended before its member left: every run, and the dry run between them,
// answers for the other bindings.
func TestADoneChainWithAGivenAwayMemberSweepsClean(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rt := newRuntime(t)
	seedSettleChain(t, rt, "ch", "done", testMasterMindID, "ch", "ch-plan")
	giveMember(t, rt, "ch", db.LeftHandover)
	dry := housekeep.GCOptions{MasterMindID: testMasterMindID, DryRun: true}
	names := func(res []housekeep.GCResult) []string {
		var out []string
		for _, r := range res {
			out = append(out, r.Name)
		}
		return out
	}

	res, err := GCDoneChains(ctx, rt, dry)
	if err != nil || !reflect.DeepEqual(names(res), []string{"ch-plan"}) {
		t.Fatalf("dry run = %v, %v, want only this machine's member", names(res), err)
	}
	if b := chainBinding(t, rt, "ch-plan"); b.State != store.StateActive {
		t.Errorf("the dry run left ch-plan %q, want it untouched", b.State)
	}
	res, err = GCDoneChains(ctx, rt, housekeep.GCOptions{MasterMindID: testMasterMindID})
	if err != nil || !reflect.DeepEqual(names(res), []string{"ch-plan"}) {
		t.Fatalf("first sweep = %v, %v, want ch-plan cleared", names(res), err)
	}
	for _, opts := range []housekeep.GCOptions{{MasterMindID: testMasterMindID}, dry} {
		if res, err := GCDoneChains(ctx, rt, opts); err != nil || len(res) != 0 {
			t.Errorf("a later sweep (dry %v) = %v, %v, want nothing to do", opts.DryRun, names(res), err)
		}
	}
}

// TestStoppingAChainWhoseAwaitedMemberWasGivenAwayEndsIt pins the stop of a
// running chain: no round of that member will ever close here, so the chain
// itself is ended, and its end reaches the member this machine still has.
func TestStoppingAChainWhoseAwaitedMemberWasGivenAwayEndsIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, kind := range []string{db.LeftTakeover, ""} {
		t.Run("left by "+kind, func(t *testing.T) {
			t.Parallel()
			rt, _ := chainRuntime(t)
			startedChain(t, rt, ChainOptions{})
			giveMember(t, rt, "shop", kind)

			res, err := ChainStop(ctx, rt, "shop")
			if err != nil || res.Action != ChainStopActionStopped {
				t.Fatalf("ChainStop = %+v, %v, want the chain stopped", res, err)
			}
			requireChainStatus(t, rt, "shop", chain.StatusStopped)
			end, err := WaitChain(ctx, rt, "shop", time.Minute, time.Millisecond, false)
			if err != nil || end.DeliverErr != nil || end.Code != WaitNeedsYou || !strings.Contains(end.Payload, "chain shop stopped") {
				t.Errorf("WaitChain = %+v, %v, want the stop delivered", end, err)
			}
			if _, err := ChainDone(ctx, rt, "shop"); err != nil {
				t.Fatalf("ChainDone: %v", err)
			}
			requireChainStatus(t, rt, "shop", chain.StatusDone)
		})
	}
}

// TestARunningChainHaltsOnAGivenAwayMember pins the tick: the chain ends once,
// its reason names the machine that has the member, and later ticks add nothing.
func TestARunningChainHaltsOnAGivenAwayMember(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, member := range []string{"shop", "shop-rev"} {
		t.Run(member, func(t *testing.T) {
			t.Parallel()
			rt, _ := chainRuntime(t)
			startedChain(t, rt, ChainOptions{})
			giveMember(t, rt, member, db.LeftTakeover)
			before := len(chainTrace(t, rt, "shop"))

			tickChains(ctx, rt)

			row := requireChainStatus(t, rt, "shop", chain.StatusHalted)
			if want := "member " + member + " gone: workshop writes it"; row.Reason != want {
				t.Errorf("halt reason = %q, want %q", row.Reason, want)
			}
			if _, err := Status(ctx, rt); err != nil {
				t.Errorf("Status of the halted chain: %v", err)
			}
			if res, err := Show(ctx, rt, ShowOptions{Name: "shop", Section: ShowTrace}); err != nil || !strings.Contains(res.Text, "halt") {
				t.Errorf("trace of the halted chain = %q, %v, want the halt", res.Text, err)
			}
			tickChains(ctx, rt)
			if after := len(chainTrace(t, rt, "shop")); after != before+1 {
				t.Errorf("trace = %d rows after two ticks, want one more than %d", after, before)
			}
			end, err := WaitChain(ctx, rt, "shop", time.Minute, time.Millisecond, false)
			if err != nil || end.DeliverErr != nil || !strings.Contains(end.Payload, "workshop writes it") {
				t.Errorf("WaitChain = %+v, %v, want the halt delivered", end, err)
			}
			if _, err := ChainDone(ctx, rt, "shop"); err != nil {
				t.Fatalf("ChainDone: %v", err)
			}
			requireChainStatus(t, rt, "shop", chain.StatusDone)
		})
	}
}

// TestAServerChainWithAGivenAwayMirrorIsDone covers a mirror another machine took
// over: the pull before the close reads the server's view without it, and the
// chain still settles here. The server is asked once and its other members'
// rounds still land.
func TestAServerChainWithAGivenAwayMirrorIsDone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 0, 0, 0))
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")
	pullRounds(t, rt, "shop")
	giveMember(t, rt, "shop", db.LeftTakeover)

	fr.getChainResp = chainPullView("shop", string(chain.StatusHalted), 1, 1, 0)
	pullRounds(t, rt, "shop")
	requireChainStatus(t, rt, "shop", chain.StatusHalted)
	if b := chainBinding(t, rt, "shop-rev"); b.Round != 2 {
		t.Errorf("shop-rev round = %d, want its closed round pulled", b.Round)
	}

	for run := 1; run <= 2; run++ {
		if _, err := ChainDone(ctx, rt, "shop"); err != nil {
			t.Fatalf("ChainDone run %d: %v", run, err)
		}
		requireChainStatus(t, rt, "shop", chain.StatusDone)
	}
	for _, other := range []string{"shop-rev", "shop-plan"} {
		if b := chainBinding(t, rt, other); b.State != store.StateDone {
			t.Errorf("member %s state = %q, want done", other, b.State)
		}
	}
}
