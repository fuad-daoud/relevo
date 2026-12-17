package relevo

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/store"
)

// branchPull is a chain on a server whose builder closed one round there, with the branch
// that round left. lose makes the branch not come, and bring lets it come again.
func branchPull(t *testing.T, status chain.Status, lose func(*fakeRemote, *fakeTransport)) (rt Runtime, fr *fakeRemote, tr *fakeTransport, bring func()) {
	t.Helper()
	fr = chainPullFake(chainPullView("shop", string(status), 1, 0, 0))
	bring = func() {
		tr.absorbErr = nil
		fr.roundBundleFunc = func(context.Context, string, string, int, string) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("bundle")), nil
		}
	}
	rt, tr = chainPullRuntime(t, fr), &fakeTransport{}
	rt.Transport = tr
	seedServerChain(t, rt, "shop")
	b := chainBinding(t, rt, "shop")
	b.Builder.LastKnown, b.RoundClosedTree = "builder-commit-0", "builder-commit-0"
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	bring()
	lose(fr, tr)
	return rt, fr, tr, bring
}

func loseBundle(fr *fakeRemote, _ *fakeTransport) {
	fr.roundBundleFunc = func(context.Context, string, string, int, string) (io.ReadCloser, error) {
		return nil, errors.New("connection reset")
	}
}

// waysToLoseABranch are the two, each with what the halt says of it.
var waysToLoseABranch = map[string]struct {
	lose    func(*fakeRemote, *fakeTransport)
	counted func(store.Binding) int
	halt    string
}{
	"the bundle does not come": {
		loseBundle, func(b store.Binding) int { return b.RemoteBundleFailures },
		"cannot fetch round bundle 1 from zen: connection reset",
	},
	"the bundle cannot be taken in": {
		func(_ *fakeRemote, tr *fakeTransport) { tr.absorbErr = errors.New("bad object") },
		func(b store.Binding) int { return b.RemoteAbsorbFailures },
		"cannot absorb round 1 from zen: bad object",
	},
}

// TestAChainsBranchThatDidNotComeIsAskedForAgain pins one pull that gets the round and not
// the branch, of a chain that is done on its server: the next pull asks from the same
// commit, and the mirror is not done before, as a done one is never pulled again.
func TestAChainsBranchThatDidNotComeIsAskedForAgain(t *testing.T) {
	t.Parallel()
	for name, way := range waysToLoseABranch {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, fr, tr, bring := branchPull(t, chain.StatusDone, way.lose)

			pullRounds(t, rt, "shop")
			b := chainBinding(t, rt, "shop")
			if b.Round != 2 || way.counted(b) != 1 || b.State != store.StateActive {
				t.Errorf("%s at round %d with %d failures, want round 1 installed and the branch counted", b.State, b.Round, way.counted(b))
			}
			if b.Builder.LastKnown != "builder-commit-0" || b.RoundClosedTree != "builder-commit-0" {
				t.Errorf("last known %q, closed tree %q, want both where the branch is", b.Builder.LastKnown, b.RoundClosedTree)
			}
			if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusRunning) || len(chainPendingChain(t, rt, "shop")) != 0 {
				t.Errorf("the mirror is %s before its branch came", row.Status)
			}

			bring()
			fr.calls, tr.absorbCalls = nil, nil
			pullRounds(t, rt, "shop")
			if n := countCalls(fr, "RoundBundle:zen:shop:1:builder-commit-0"); n != 1 || len(tr.absorbCalls) != 1 {
				t.Errorf("asked %d times and took in %d bundles, want one: %v", n, len(tr.absorbCalls), fr.calls)
			}
			b = chainBinding(t, rt, "shop")
			if b.Builder.LastKnown != "builder-commit-1" || b.RoundClosedTree != "builder-commit-1" || way.counted(b) != 0 || b.Round != 2 {
				t.Errorf("last known %q, closed tree %q, %d failures at round %d, want the branch here",
					b.Builder.LastKnown, b.RoundClosedTree, way.counted(b), b.Round)
			}
			if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusDone) || len(chainPendingChain(t, rt, "shop")) != 1 {
				t.Errorf("the mirror is %s with %d deliveries, want it done and told once", row.Status, len(chainPendingChain(t, rt, "shop")))
			}
		})
	}
}

// TestAChainsBranchThatNeverComesNeedsItsOwner pins the budget, the one sentence a person
// reads, and that it goes when the branch came.
func TestAChainsBranchThatNeverComesNeedsItsOwner(t *testing.T) {
	t.Parallel()
	for name, way := range waysToLoseABranch {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, _, _, bring := branchPull(t, chain.StatusRunning, way.lose)
			for n := 1; n <= catchUpFailureBudget+1; n++ {
				pullRounds(t, rt, "shop")
				b := chainBinding(t, rt, "shop")
				if way.counted(b) != n || (b.State == store.StateNeedsYou) != (n >= catchUpFailureBudget) {
					t.Fatalf("after %d failures: %d counted, %s", n, way.counted(b), b.State)
				}
			}
			if b := chainBinding(t, rt, "shop"); b.Halt != way.halt {
				t.Errorf("halt = %q, want %q", b.Halt, way.halt)
			}
			if told := haltEntries(t, rt, "shop"); len(told) != 1 {
				t.Errorf("halt entries = %+v, want one", told)
			}
			bring()
			pullRounds(t, rt, "shop")
			if b := chainBinding(t, rt, "shop"); b.State != store.StateActive || b.Halt != "" || b.Builder.LastKnown != "builder-commit-1" {
				t.Errorf("after the branch came: %s %q at %s", b.State, b.Halt, b.Builder.LastKnown)
			}
		})
	}
}

// TestAChainsBranchHaltThatCannotBeToldIsToldLater uses up the budget while the member's
// log takes no entry: the count is saved, and a later pull tells it.
func TestAChainsBranchHaltThatCannotBeToldIsToldLater(t *testing.T) {
	t.Parallel()
	rt, _, _, _ := branchPull(t, chain.StatusRunning, loseBundle)
	pullRounds(t, rt, "shop")
	b := chainBinding(t, rt, "shop")
	b.RemoteBundleFailures = catchUpFailureBudget - 1
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	fillLogLeavingRoom(t, rt, "shop", 0)
	pullRounds(t, rt, "shop")
	if b := chainBinding(t, rt, "shop"); b.RemoteBundleFailures != catchUpFailureBudget || b.State != store.StateActive {
		t.Fatalf("with a full log: %s with %d failures, want nothing claimed to be told", b.State, b.RemoteBundleFailures)
	}
	freeLogRoom(t, rt, "shop")
	pullRounds(t, rt, "shop")
	if b := chainBinding(t, rt, "shop"); b.State != store.StateNeedsYou || len(haltEntries(t, rt, "shop")) != 1 {
		t.Errorf("with room again: %s %q, want the halt told", b.State, b.Halt)
	}
}

// TestAPullTellsOfTheFileBeforeTheBranch pins a pull that gets neither: the owner is asked
// once, for the file that holds the round back.
func TestAPullTellsOfTheFileBeforeTheBranch(t *testing.T) {
	t.Parallel()
	rt, fr, _, _ := branchPull(t, chain.StatusRunning, loseBundle)
	fr.roundFileFunc = chainPullRoundFilesFail("shop", chainPullFiles())
	for range catchUpFailureBudget {
		pullRounds(t, rt, "shop")
	}
	b := chainBinding(t, rt, "shop")
	if b.RemoteBundleFailures != 0 || b.RemoteFileFailures != catchUpFailureBudget || !strings.HasPrefix(b.Halt, "cannot bring home ") {
		t.Errorf("%d bundle and %d file failures, halt %q, want only the file's", b.RemoteBundleFailures, b.RemoteFileFailures, b.Halt)
	}
	if told := haltEntries(t, rt, "shop"); len(told) != 1 || b.Builder.LastKnown != "builder-commit-0" {
		t.Errorf("halt entries = %+v at %s, want one and the branch where it was", told, b.Builder.LastKnown)
	}
}

// TestAPullEndsWhenGitCannotSayWhereTheBranchIs pins that such a pull moves nothing.
func TestAPullEndsWhenGitCannotSayWhereTheBranchIs(t *testing.T) {
	t.Parallel()
	rt, _, _, _ := branchPull(t, chain.StatusRunning, func(*fakeRemote, *fakeTransport) {})
	b := chainBinding(t, rt, "shop")
	b.Branch = "mine"
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	broken := errors.New("git is gone")
	rt.Git = &fakeGit{refSHAErr: broken}
	if err := chainPullServers(context.Background(), rt); !errors.Is(err, broken) {
		t.Errorf("chainPullServers = %v, want %v", err, broken)
	}
	if b := chainBinding(t, rt, "shop"); b.Round != 1 || b.Builder.LastKnown != "builder-commit-0" {
		t.Errorf("round %d at %s, want the member where it was", b.Round, b.Builder.LastKnown)
	}
}

// checkOutBranch makes git refuse to move the branch, as it does while it is checked out.
func checkOutBranch(tr *fakeTransport) {
	tr.absorbErr = errors.New("refusing to fetch into branch 'refs/heads/relevo/shop' checked out at '/x'")
}

// TestACheckedOutBranchEndsARunOfFailures pins a branch that failed to come once and is
// checked out here from then on: the failure is not counted on, so the chain's end is told.
func TestACheckedOutBranchEndsARunOfFailures(t *testing.T) {
	t.Parallel()
	for name, way := range waysToLoseABranch {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, _, tr, bring := branchPull(t, chain.StatusDone, way.lose)
			pullRounds(t, rt, "shop")
			if b := chainBinding(t, rt, "shop"); way.counted(b) != 1 {
				t.Fatalf("%d failures counted, want one", way.counted(b))
			}

			bring()
			checkOutBranch(tr)
			pullRounds(t, rt, "shop")
			pullRounds(t, rt, "shop")
			b := chainBinding(t, rt, "shop")
			if way.counted(b) != 0 || b.State != store.StateActive || b.Builder.LastKnown != "builder-commit-0" {
				t.Errorf("%s with %d failures at %s, want none and the branch where it is", b.State, way.counted(b), b.Builder.LastKnown)
			}
			if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusDone) || len(chainPendingChain(t, rt, "shop")) != 1 {
				t.Errorf("the mirror is %s with %d deliveries, want it done and told once", row.Status, len(chainPendingChain(t, rt, "shop")))
			}
		})
	}
}

// TestABranchThatIsHereEndsARunOfFailures pins a server whose branch is back at the commit
// this machine has: no bundle is asked for, so nothing else would end the count.
func TestABranchThatIsHereEndsARunOfFailures(t *testing.T) {
	t.Parallel()
	for name, way := range waysToLoseABranch {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, fr, _, _ := branchPull(t, chain.StatusDone, way.lose)
			pullRounds(t, rt, "shop")
			fr.getChainResp.Members[0].View.ResultCommit = "builder-commit-0"
			fr.calls = nil
			pullRounds(t, rt, "shop")
			if n := countCalls(fr, "RoundBundle:zen:shop:1:builder-commit-0"); n != 0 {
				t.Errorf("asked for %d bundles, want none", n)
			}
			if b := chainBinding(t, rt, "shop"); way.counted(b) != 0 {
				t.Errorf("%d failures left, want none", way.counted(b))
			}
			if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusDone) || len(chainPendingChain(t, rt, "shop")) != 1 {
				t.Errorf("the mirror is %s with %d deliveries, want it done and told once", row.Status, len(chainPendingChain(t, rt, "shop")))
			}
		})
	}
}

// TestAnEndedRunOfBranchFailuresKeepsAnotherHalt pins a member that asks its owner for
// something else while failures of its branch are still counted: the branch takes back
// only what it asked for itself.
func TestAnEndedRunOfBranchFailuresKeepsAnotherHalt(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ file, branch int }{
		"another reason":                             {0, 1},
		"a file that does not come":                  {catchUpFailureBudget, 1},
		"a file, after the branch had asked as well": {catchUpFailureBudget, catchUpFailureBudget},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, fr, tr, bring := branchPull(t, chain.StatusRunning, loseBundle)
			b := chainBinding(t, rt, "shop")
			if c.file > 0 {
				fr.roundFileFunc = chainPullRoundFilesFail("shop", chainPullFiles())
				b.RemoteFileFailures, b.RemoteBundleFailures = c.file, c.branch
			} else {
				pullRounds(t, rt, "shop")
				if b = chainBinding(t, rt, "shop"); b.RemoteBundleFailures != c.branch {
					t.Fatalf("%d failures counted, want %d", b.RemoteBundleFailures, c.branch)
				}
			}
			haltIn(t, rt, b, "shop: something else")

			bring()
			checkOutBranch(tr)
			pullRounds(t, rt, "shop")
			got := chainBinding(t, rt, "shop")
			if got.RemoteBundleFailures != 0 || got.State != store.StateNeedsYou || got.Halt != "something else" {
				t.Errorf("%s %q with %d failures, want the halt as it was and none", got.State, got.Halt, got.RemoteBundleFailures)
			}
			if told := haltEntries(t, rt, "shop"); len(told) != 1 {
				t.Errorf("halt entries = %+v, want one", told)
			}
		})
	}
}
