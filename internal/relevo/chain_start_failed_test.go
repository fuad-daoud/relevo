package relevo

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// refuseChainUpdates has the database refuse what a chain that is as when says would become,
// until allow is called.
func refuseChainUpdates(t *testing.T, rt Runtime, when string) (allow func()) {
	t.Helper()
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
	run := func(stmt string) {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	run(`CREATE TRIGGER full BEFORE UPDATE ON chain WHEN ` + when + ` BEGIN SELECT RAISE(ABORT, 'full'); END`)
	return func() { run(`DROP TRIGGER full`) }
}

// requireHaltedAtStart checks that shop waits for a human who is told why, with all it needs
// to go on, and that no tick starts it.
func requireHaltedAtStart(t *testing.T, rt Runtime) {
	t.Helper()
	for range 2 {
		if err := NewDaemon(rt, 0).Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	row := flowChainRow(t, rt)
	if row.Status != string(workflow.StatusHalted) || !strings.HasPrefix(row.Reason, "could not start: ") {
		t.Errorf("the chain is %s (%q), want it halted because it could not start", row.Status, row.Reason)
	}
	if _, err := os.Stat(rt.Store.ChainPlanPath("shop", 1)); err != nil {
		t.Errorf("the plan of the chain: %v", err)
	}
	if n := runnerOf(t, rt).started; n != 0 {
		t.Errorf("%d processes were started, want none", n)
	}
}

// TestAChainThatCouldNotStartWaitsForAHuman: the worktree of a chain that is saved stays, so
// a resume starts it once the cause is gone.
func TestAChainThatCouldNotStartWaitsForAHuman(t *testing.T) {
	t.Parallel()
	r := newFlowRun(t)
	allow := refuseChainUpdates(t, r.rt, `NEW.status = 'running'`)
	_, err := tryFlowChain(t, r.rt, sameMemberFlow)
	if err == nil || !strings.Contains(err.Error(), "relevo chain --resume --name shop") {
		t.Fatalf("err = %v, want the command that starts the chain", err)
	}
	git := r.rt.Git.(*fakeGit)
	if len(git.removeWorktreeCalls)+len(git.deleteBranchCalls) != 0 {
		t.Errorf("removed %+v and %+v of a chain that is saved", git.removeWorktreeCalls, git.deleteBranchCalls)
	}
	requireHaltedAtStart(t, r.rt)

	allow()
	if _, err := ChainResume(context.Background(), r.rt, ResumeOptions{Name: "shop"}); err != nil {
		t.Fatal(err)
	}
	r.until(t, "", -1)
	if row := flowChainRow(t, r.rt); row.Status != string(workflow.StatusDone) || r.fr.started != 4 {
		t.Errorf("the chain is %s (%q) after %d starts, want it done after 4", row.Status, row.Reason, r.fr.started)
	}
}

// TestAChainWhoseStartWasNotSavedGoesOn: its round runs, so the chain is not halted, and the
// next tick takes the round as it is.
func TestAChainWhoseStartWasNotSavedGoesOn(t *testing.T) {
	t.Parallel()
	want := undisturbed(t, sameMemberFlow)
	r := newFlowRun(t)
	allow := refuseChainUpdates(t, r.rt, `NEW.awaiting_round = 1`)
	if _, err := tryFlowChain(t, r.rt, sameMemberFlow); err == nil || !strings.Contains(err.Error(), "goes on") {
		t.Fatalf("err = %v, want that the daemon goes on with the start", err)
	}
	if row := flowChainRow(t, r.rt); row.Status != string(workflow.StatusRunning) || r.fr.started != 1 {
		t.Fatalf("the chain is %s after %d starts, want it running after 1", row.Status, r.fr.started)
	}
	if n := len(r.rt.Git.(*fakeGit).removeWorktreeCalls); n != 0 {
		t.Error("the worktree of a round that runs was removed")
	}
	allow()
	r.finished(t, want)
}

// TestAServedChainThatCouldNotStartWaitsForAHuman: the server answers with the halted chain,
// and keeps its worktree.
func TestAServedChainThatCouldNotStartWaitsForAHuman(t *testing.T) {
	t.Parallel()
	rt, _, _ := servedChainRuntime(t)
	plan, err := ServedChainPreflight(rt, servedChainRequest(t, rt, "shop", nil))
	if err != nil {
		t.Fatal(err)
	}
	refuseChainUpdates(t, rt, `NEW.status = 'running'`)
	res, err := ServedChainCreate(context.Background(), rt, plan, rt.Store.WorktreePath("shop"))
	if err != nil || res.Chain.Status != string(workflow.StatusHalted) {
		t.Errorf("the create returns a chain that is %q, %v, want it halted", res.Chain.Status, err)
	}
	requireHaltedAtStart(t, rt)
}

// TestAFailedStartKeepsTheServersBinding: the chain that is saved here needs it for its resume.
func TestAFailedStartKeepsTheServersBinding(t *testing.T) {
	t.Parallel()
	fr := chainRemoteFake()
	rt, _, _ := chainRemoteRuntime(t, fr)
	refuseChainUpdates(t, rt, `NEW.status = 'running'`)
	_, err := ChainStart(context.Background(), rt, ChainOptions{
		Name: "shop", Plans: []string{writePlan(t, "p")}, Feature: "auth", MasterMindID: testMasterMindName,
	})
	if err == nil || !strings.Contains(err.Error(), "relevo chain --resume --name shop") {
		t.Errorf("err = %v, want the command that starts the chain", err)
	}
	if slices.Contains(fr.calls, "Unbind:zen:shop") {
		t.Errorf("calls = %v, want the server's binding kept", fr.calls)
	}
	requireHaltedAtStart(t, rt)
}

// TestAServersHaltedStartIsTold: the server has saved the chain, so it is known here too, and
// whoever starts it reads that it does not run.
func TestAServersHaltedStartIsTold(t *testing.T) {
	t.Parallel()
	fr := chainServerFake()
	fr.createChainResp.Status, fr.createChainResp.Reason = string(workflow.StatusHalted), "could not start: disk full"
	rt, _, _ := chainServerRuntime(t, fr)
	_, err := ChainStart(context.Background(), rt, chainServerOpts(t))
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("err = %v, want why the chain does not run", err)
	}
	if row := chainStoredRow(t, rt, "shop"); row.Status != string(workflow.StatusHalted) {
		t.Errorf("the chain is %s here, want it halted", row.Status)
	}
}
