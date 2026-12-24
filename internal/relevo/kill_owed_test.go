package relevo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/consult"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// killChainFlow hands one builder two rounds, the second once the first has closed.
const killChainFlow = `{
  "name": "twice",
  "inputs": {"plans": "required"},
  "start": "plans",
  "steps": {
    "plans": {"for-each": "plans", "on": {"next": "build", "empty": "done"}},
    "build": {"run": "builder", "seed": "{{plans.current}}", "on": {"done": "polish"}},
    "polish": {"run": "builder", "seed": "polish the build", "on": {"done": "done"}}
  }
}
`

// killGateLog is what the failing check prints, with the code its supervisor adds.
const killGateLog = "FAIL github.com/example/pkg\nrelevo-exit:2\n"

// chainThrough is workThrough for a chain's builder: the chain is started, and each round it
// sends ends with a report until the chain is done.
func (w *toldWorld) chainThrough(t *testing.T, phase func(string)) {
	t.Helper()
	w.survivors(t)
	phase("start")
	if _, err := w.rt.Store.Chain("shop"); errors.Is(err, store.ErrNotFound) {
		startFlowChain(t, w.rt, killChainFlow)
	} else if err != nil {
		t.Fatalf("Chain: %v", err)
	}
	phase("close")
	for range 8 {
		c, err := w.rt.Store.Chain("shop")
		if err != nil {
			t.Fatalf("Chain: %v", err)
		}
		if c.Status != string(workflow.StatusRunning) {
			break
		}
		b := w.chainBuilder(t)
		if w.endsNow(t, b.Name, b.Round) {
			w.closeRound(t, b.Name, chainDoneBody())
			w.exit(t, b.Builder.PID, w.rt.Store.StreamPath(b.Name, b.Round))
		}
		w.now = w.now.Add(markerRusageGrace)
		w.ticks(t, 2)
	}
	phase("")
}

// survivors has the processes that a killed relevo had started run on, as a runner or a
// check does when the relevo that started it dies, until the test ends them; and settles
// their starts, as each relevo that opens the stores does before it looks.
func (w *toldWorld) survivors(t *testing.T) {
	t.Helper()
	for _, r := range openRunners(t, w.rt) {
		if r.PID != 0 {
			w.fr.script(r.PID, true)
		}
	}
	if err := w.rt.Store.WithLock(func(*store.Tx) error { return nil }); err != nil {
		t.Fatalf("WithLock: %v", err)
	}
	if b, err := w.rt.Store.Load("webshop"); err == nil {
		for _, c := range b.Consults {
			w.fr.script(c.Endpoint.PID, true)
		}
	}
}

// endsNow reports whether name's round is open and its runner has not said yet that it
// is done, which a runner says once.
func (w *toldWorld) endsNow(t *testing.T, name string, round int) bool {
	t.Helper()
	if _, err := os.Stat(w.rt.Store.DonePath(name, round)); err == nil {
		return false
	}
	return store.RoundOpen(chainLog(t, w.rt, name), round)
}

// chainBuilder is the chain's one member.
func (w *toldWorld) chainBuilder(t *testing.T) store.Binding {
	t.Helper()
	members, err := w.rt.Store.ChainMembers("shop")
	if err != nil || len(members) != 1 {
		t.Fatalf("members = %+v, %v, want the builder alone", members, err)
	}
	return chainBinding(t, w.rt, members[0].Binding)
}

// requireChainDone checks that the chain got to its end, and that each of its rounds was
// sent once.
func (w *toldWorld) requireChainDone(t *testing.T) {
	t.Helper()
	c, err := w.rt.Store.Chain("shop")
	if err != nil {
		t.Fatalf("Chain: %v", err)
	}
	b := w.chainBuilder(t)
	if c.Status != string(workflow.StatusDone) || b.Round != 3 || b.OwedChain != nil {
		t.Errorf("the chain is %s (%q) with its builder on round %d owing %+v, want it done after two rounds and nothing owed",
			c.Status, c.Reason, b.Round, b.OwedChain)
	}
	sent := map[int]int{}
	for _, e := range chainLog(t, w.rt, b.Name) {
		if e.Direction == store.DirToBuilder && e.Kind == store.KindPrompt {
			sent[e.Round]++
		}
	}
	if sent[1] != 1 || sent[2] != 1 || len(sent) != 2 {
		t.Errorf("the rounds were sent %v times, want rounds 1 and 2 once each", sent)
	}
}

// repairThrough is workThrough for a builder whose check fails on its first round: the
// round is started, it ends, its check fails, and the repair round it bought is started.
func (w *toldWorld) repairThrough(t *testing.T, dir string, phase func(string)) {
	t.Helper()
	ctx := context.Background()
	plan := filepath.Join(dir, "plan.md")
	if err := os.WriteFile(plan, []byte("do it"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.survivors(t)
	phase("start")
	_, err := w.rt.Store.Load("webshop")
	if errors.Is(err, store.ErrNotFound) {
		_, err = Bind(ctx, w.rt, BindOptions{Name: "webshop", Candidate: testClaudeRef, MasterMindID: testMasterMindName, CWD: "/repo", Gate: "make check", Regate: ptr(1)})
	}
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if b := w.webshop(t); b.Round == 1 && !HasPromptEntry(chainLog(t, w.rt, "webshop"), 1) {
		if _, err := Send(ctx, w.rt, "webshop", plan, SendOptions{}); err != nil {
			t.Fatalf("Send: %v", err)
		}
	}
	phase("close")
	for range 8 {
		b := w.webshop(t)
		if b.Round != 1 {
			break
		}
		if w.endsNow(t, "webshop", 1) {
			w.closeRound(t, "webshop", "it is done")
			w.exit(t, b.Builder.PID, w.rt.Store.StreamPath("webshop", 1))
		}
		if b.GateRun != nil {
			writeTestFile(t, w.rt.Store.GateLogPath("webshop", 1), killGateLog)
			w.fr.script(b.GateRun.PID, false)
			w.fr.exit(b.GateRun.PID, 2)
		}
		w.now = w.now.Add(markerRusageGrace)
		w.ticks(t, 2)
	}
	w.ticks(t, 2)
	phase("")
}

// requireRepaired checks that the failing check bought one repair round, sent once.
func (w *toldWorld) requireRepaired(t *testing.T) {
	t.Helper()
	b := w.webshop(t)
	if b.Round != 2 || b.RepairCount != 1 || b.OwedRepair != 0 {
		t.Errorf("webshop is on round %d after %d repairs owing %d, want the repair round 2 and nothing owed", b.Round, b.RepairCount, b.OwedRepair)
	}
	var notes []string
	for _, e := range chainLog(t, w.rt, "webshop") {
		if e.Round == 2 && e.Direction == store.DirToBuilder && e.Kind == store.KindPrompt {
			notes = append(notes, e.Note)
		}
	}
	if len(notes) != 1 || notes[0] != "repair 1/1" {
		t.Errorf("round 2 was sent as %q, want one repair", notes)
	}
	if rec := gateRecordFor(t, w.rt, "webshop", 1); rec == nil || rec.Result != "fail" {
		t.Errorf("the check of round 1 is %+v, want it failed", rec)
	}
}

// verifyTrees is a git whose throwaway worktrees are folders, so that one a killed relevo
// left is in the way of the next, as it is for git.
type verifyTrees struct{ *fakeGit }

func (g verifyTrees) AddDetachedWorktree(_ context.Context, _, path, _ string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		return fmt.Errorf("%q already exists", path)
	}
	return nil
}

func (g verifyTrees) RemoveWorktree(_ context.Context, _, path string, _ bool) error {
	return os.RemoveAll(path)
}

// requireVerified checks that round 1 got its reviewer, asked once and running, and that
// nothing of it is owed.
func (w *toldWorld) requireVerified(t *testing.T) {
	t.Helper()
	b := w.webshop(t)
	if len(b.Consults) != 1 || b.Consults[0].Role != consult.VerifyRole || b.Consults[0].Round != 1 || b.Consults[0].State != store.ConsultRunning {
		t.Errorf("the reviewers are %+v, want one of round 1, running", b.Consults)
	}
	var asked []string
	for _, e := range chainLog(t, w.rt, "webshop") {
		if e.Direction == store.DirToConsult && e.Kind == store.KindAsk {
			asked = append(asked, e.Note)
		}
	}
	if len(b.Consults) == 1 && (len(asked) != 1 || asked[0] != consult.VerifyRole+" "+b.Consults[0].ID) {
		t.Errorf("the reviewers were asked as %q, want the one asked once", asked)
	}
}
