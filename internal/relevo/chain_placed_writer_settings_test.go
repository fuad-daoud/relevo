package relevo

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// placedWriterRuntime is a machine with a config of its own whose builder runs
// on fr's server.
func placedWriterRuntime(t *testing.T, fr *fakeRemote) (Runtime, *fakeGit) {
	t.Helper()
	rt, fg, _ := chainRemoteRuntime(t, fr)
	stubRemoteSend(&rt)
	rt.Config = auditStore(t)
	putZen(t, rt)
	putConfig(t, rt, config.Candidates, chainConfigCandidates)
	putConfig(t, rt, config.Agents, chainConfigAgent("Build it."))
	putConfig(t, rt, config.Actors, placedBuilder(chainConfigActors(chainConfigList)))
	return reloadedConfig(t, rt), fg
}

// placedBuilder is actors with the builder placed on zen.
func placedBuilder(actors string) string {
	return strings.Replace(actors, `"agent":"mine"`, `"agent":"mine","placement":["zen"]`, 1)
}

// haltPlacedChain starts a chain with its builder on fr's server and halts it
// through that builder.
func haltPlacedChain(t *testing.T, rt Runtime, fr *fakeRemote) {
	t.Helper()
	startedChain(t, rt, ChainOptions{})
	if !chainBinding(t, rt, "shop").Builder.Remote() {
		t.Fatal("the builder is not on the server")
	}
	remoteChainClose(t, rt, fr, "shop", remote.BindingView{}, map[string]string{"report": chainHaltedBody("stuck"), "diff": ""})
	if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusHalted) {
		t.Fatalf("chain = %s (%s), want halted", row.Status, row.Reason)
	}
}

// A check that names this machine's home directory goes to the server of a placed
// writer with each of its rounds, so it is refused when it is given: at the start
// before the server has anything, and at a resume before the chain changes.
func TestPlacedWritersCheckNamingThisMachineIsRefused(t *testing.T) {
	t.Parallel()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	check := home + "/bin/check.sh"
	const want = "the round's settings name a directory of this machine"

	fr := chainCheckFake()
	rt, fg := placedWriterRuntime(t, fr)
	if _, err := ChainStart(context.Background(), rt, startedChainOptions(t, ChainOptions{Gate: check})); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("start: err = %v, want %q", err, want)
	}
	assertNothingCreated(t, rt, fg, "shop")
	if slices.ContainsFunc(fr.calls, func(c string) bool { return strings.HasPrefix(c, "CreateBinding:") }) {
		t.Errorf("calls = %v, want nothing created on the server", fr.calls)
	}

	fr = chainCheckFake()
	rt, _ = placedWriterRuntime(t, fr)
	haltPlacedChain(t, rt, fr)
	before := chainStoredRow(t, rt, "shop")
	fr.calls = nil
	if _, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop", Gate: check}); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("resume: err = %v, want %q", err, want)
	}
	after := chainStoredRow(t, rt, "shop")
	if after.Status != string(chain.StatusHalted) || string(after.WorkflowJSON) != string(before.WorkflowJSON) {
		t.Errorf("chain = %s with workflow %s, want it as it was", after.Status, after.WorkflowJSON)
	}
	if slices.ContainsFunc(fr.calls, func(c string) bool { return !strings.HasPrefix(c, "WhoAmI:") }) {
		t.Errorf("calls = %v, want nothing asked of the server but what it can do", fr.calls)
	}
}

// A placed writer whose candidate is gone from the config takes the first of the
// current list and stays on its server: the tree of its rounds is there.
func TestResumeMovesAPlacedWriterToTheCurrentCandidate(t *testing.T) {
	t.Parallel()
	fr := chainCheckFake()
	rt, _ := placedWriterRuntime(t, fr)
	haltPlacedChain(t, rt, fr)
	before := chainBinding(t, rt, "shop")
	if before.BuilderCandidate != "claude/test/m" {
		t.Fatalf("builder on %q before the resume", before.BuilderCandidate)
	}
	putConfig(t, rt, config.Actors, placedBuilder(chainConfigActors(`["claude/late/m"]`)))
	putConfig(t, rt, config.Candidates, `[{"harness":"claude","provider":"late","model":"m"}]`)
	rt = reloadedConfig(t, rt)
	resumeShop(t, rt, ResumeOptions{})

	b := chainBinding(t, rt, "shop")
	if b.BuilderCandidate != "claude/late/m" || b.Builder.Kind != "claude" {
		t.Errorf("builder = %q on %q, want the current claude/late/m", b.BuilderCandidate, b.Builder.Kind)
	}
	if !b.Builder.Remote() || b.Builder.Server != "zen" || b.Branch != before.Branch || b.Worktree != "" || b.Builder.LastShipped != before.Builder.LastShipped {
		t.Errorf("builder = %+v with branch %q, want it still on zen with its branch", b.Builder, b.Branch)
	}
}
