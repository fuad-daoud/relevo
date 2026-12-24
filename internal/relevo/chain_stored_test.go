package relevo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/view"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// storedChains is a machine's chains as the v0.27.3 release stored and printed
// them, with every directory of that machine written as /scratch.
type storedChains struct {
	Chains []struct {
		Name, Status, Reason, Phase, Step                            string
		Plan, Plans, Corrections, AwaitingRound                      int
		AwaitingMember, Builder, Reviewer, Planner, Security, Parent string
		PlanPaths, Settings, Workflow, State                         json.RawMessage
		Members                                                      []db.ChainMemberRow
		Events                                                       []struct {
			Step, Member  string
			Round, Plan   int
			Event, Action json.RawMessage
			Reason        string
		}
		Trace []string
	}
	Bindings   []store.Binding
	Status     []string
	StatusLine []string
}

// storedRaw is one stored document as the database holds it: on one line, with
// the escapes it was written with.
func storedRaw(t *testing.T, doc json.RawMessage) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := json.Compact(&out, doc); err != nil {
		t.Fatalf("compact a stored document: %v", err)
	}
	return out.Bytes()
}

// plantStored writes a stored fixture's chains into rt and returns it, its
// directories moved under one this test owns.
func plantStored(t *testing.T, rt Runtime, name string) storedChains {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "stored", name+".json"))
	if err != nil {
		t.Fatalf("read the stored chains: %v", err)
	}
	var doc storedChains
	if err := json.Unmarshal(bytes.ReplaceAll(raw, []byte("/scratch"), []byte(t.TempDir())), &doc); err != nil {
		t.Fatalf("decode the stored chains: %v", err)
	}
	for _, c := range doc.Chains {
		var members []store.Binding
		for _, m := range c.Members {
			for _, b := range doc.Bindings {
				if b.Name == m.Binding {
					members = append(members, b)
				}
			}
		}
		row := db.ChainRow{
			ID: db.NewID(), Name: c.Name, Status: c.Status, Reason: c.Reason, Phase: c.Phase, Step: c.Step,
			Plan: c.Plan, Plans: c.Plans, Corrections: c.Corrections,
			AwaitingMember: c.AwaitingMember, AwaitingRound: c.AwaitingRound,
			Builder: c.Builder, Reviewer: c.Reviewer, Planner: c.Planner, Security: c.Security, Parent: c.Parent,
			PlanPathsJSON: storedRaw(t, c.PlanPaths), SettingsJSON: storedRaw(t, c.Settings),
			WorkflowJSON: storedRaw(t, c.Workflow), StateJSON: storedRaw(t, c.State),
			MasterMindID: testMasterMindID, CreatedAt: baseTime, UpdatedAt: baseTime,
		}
		if len(members) > 0 {
			row.Worktree, row.Branch = members[0].Worktree, members[0].Branch
		}
		if err := rt.Store.WithLock(func(tx *store.Tx) error {
			if err := tx.CreateChain(row, members); err != nil {
				return err
			}
			for _, e := range c.Events {
				if err := tx.ChainEventAppend(c.Name, db.ChainEventRow{
					TS: baseTime, Step: e.Step, Member: e.Member, Round: e.Round, Plan: e.Plan,
					Event: string(storedRaw(t, e.Event)), Action: string(storedRaw(t, e.Action)), Reason: e.Reason,
				}); err != nil {
					return err
				}
			}
			if c.Status != string(workflow.StatusStopped) {
				return nil
			}
			// The stop told the MasterMind, and nothing has collected it yet.
			return tx.AppendLog(c.Name, store.LogEntry{
				TS: baseTime, Round: 1, Direction: store.DirToMasterMind, Kind: store.KindChain, Payload: "chain stopped",
			})
		}); err != nil {
			t.Fatalf("plant %s: %v", c.Name, err)
		}
	}
	return doc
}

// assertStoredShows asserts every planted chain reads as its fixture prints it:
// its trace, its definition, and how status lists it. A fixture holds what
// v0.27.3 printed, save that a chain of parallel steps lists its parts as the
// ordinary chains they are stored as and shows its moves by their stored word.
func assertStoredShows(t *testing.T, rt Runtime, doc storedChains) {
	t.Helper()
	ctx := context.Background()
	for _, c := range doc.Chains {
		trace, err := Show(ctx, rt, ShowOptions{Name: c.Name, Section: ShowTrace})
		if err != nil {
			t.Fatalf("show %s --trace: %v", c.Name, err)
		}
		var lines strings.Builder
		for _, line := range c.Trace {
			lines.WriteString(line + "\n")
		}
		if want := lines.String(); trace.Text != want {
			t.Errorf("show %s --trace =\n%s\nwant\n%s", c.Name, trace.Text, want)
		}
		def, err := Show(ctx, rt, ShowOptions{Name: c.Name, Section: ShowWorkflow})
		if err != nil {
			t.Fatalf("show %s --workflow: %v", c.Name, err)
		}
		var want bytes.Buffer
		if err := json.Indent(&want, storedRaw(t, c.Workflow), "", "  "); err != nil {
			t.Fatalf("indent: %v", err)
		}
		if def.Text != want.String()+"\n" {
			t.Errorf("show %s --workflow =\n%s\nwant\n%s", c.Name, def.Text, want.String())
		}
	}
	rep, err := Status(ctx, rt)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if got, want := view.RenderStatus(rep), strings.Join(doc.Status, "\n"); got != want {
		t.Errorf("status =\n%s\nwant\n%s", got, want)
	}
	if got, want := view.RenderStatusLine(rep, baseTime, 120), strings.Join(doc.StatusLine, "\n"); got != want {
		t.Errorf("status line =\n%s\nwant\n%s", got, want)
	}
}

// TestStoredShippedChainsShowAndResume pins the chains earlier releases left:
// each reads as it did, and a resume carries it on over the definition it stored
// to its end, the oldest default with no cleanup steps included.
func TestStoredShippedChainsShowAndResume(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"default", "default-oldest", "direct-fix"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			rt, _ := chainRuntime(t)
			doc := plantStored(t, rt, name)
			assertStoredShows(t, rt, doc)

			if _, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop"}); err != nil {
				t.Fatalf("ChainResume: %v", err)
			}
			r := &shippedRun{t: t, rt: rt, answers: map[string][]string{}}
			r.walk()
			if status, _, _ := r.state(); status != string(workflow.StatusDone) {
				t.Errorf("the resumed chain ended %s, want done", status)
			}
			r.trace()
			assertChainGolden(t, "stored-"+name, r.out.String())
			after := flowChainRow(t, rt)
			if !bytes.Equal(after.WorkflowJSON, storedRaw(t, doc.Chains[0].Workflow)) {
				t.Errorf("the resume rewrote the stored definition:\n%s", after.WorkflowJSON)
			}
		})
	}
}

// storedCustomRefusals is why each stored custom chain cannot go on.
var storedCustomRefusals = map[string]string{
	"custom-running":              `workflow "triage-first" is a custom one, which relevo no longer runs; start a new chain`,
	"custom-stopped":              `workflow "triage-first" is a custom one, which relevo no longer runs; start a new chain`,
	"split-stopped":               `workflow "parent" is a custom one, which relevo no longer runs; start a new chain`,
	"split-named-default-running": `workflow "default" has parts this relevo cannot run; start a new chain`,
	"split-named-default-stopped": `workflow "default" has parts this relevo cannot run; start a new chain`,
}

// TestStoredCustomChainsShowButDoNotResume pins the chains nothing runs any
// more: their trace, definition and status still read, and a resume is refused
// in one sentence with nothing written.
func TestStoredCustomChainsShowButDoNotResume(t *testing.T) {
	t.Parallel()

	for name, why := range storedCustomRefusals {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			rt, _ := chainRuntime(t)
			assertStoredShows(t, rt, plantStored(t, rt, name))
			if strings.HasSuffix(name, "-running") {
				return
			}
			before := flowChainRow(t, rt)
			_, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop"})
			if want := "chain shop cannot be resumed: " + why; err == nil || err.Error() != want {
				t.Errorf("ChainResume = %v, want %q", err, want)
			}
			if after := flowChainRow(t, rt); !reflect.DeepEqual(before, after) {
				t.Errorf("the refused resume changed the chain:\n%+v\nwas\n%+v", after, before)
			}
		})
	}
}

// TestStoredCustomChainHaltsAtItsNextStep pins a custom chain an upgrade caught
// mid-round: the round closes as it would have, and the chain halts there.
func TestStoredCustomChainHaltsAtItsNextStep(t *testing.T) {
	t.Parallel()

	rt, _ := chainRuntime(t)
	plantStored(t, rt, "custom-running")
	tickChainChecks(context.Background(), rt)
	if row := flowChainRow(t, rt); row.Status != "running" {
		t.Fatalf("the chain is %s with its round open, want running", row.Status)
	}
	flowAdvance(t, rt, workflow.Event{Kind: workflow.EventStepClosed, Step: "build", Member: "builder", Round: 1, Status: "done"})
	row := flowChainRow(t, rt)
	if want := storedCustomRefusals["custom-running"]; row.Status != "halted" || row.Reason != want {
		t.Errorf("chain = %s (%q), want halted (%q)", row.Status, row.Reason, want)
	}
	if _, err := rt.Store.ChainCheck("shop", 1); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("ChainCheck = %v, want no check started", err)
	}
	assertStoredOffersOnlyDone(t, rt, row.Reason)
}

// assertStoredOffersOnlyDone asserts shop's one end delivery and its next move
// name the close and no resume, and that the close they name works.
func assertStoredOffersOnlyDone(t *testing.T, rt Runtime, reason string) {
	t.Helper()
	ends := storedEnds(t, rt)
	if len(ends) != 1 {
		t.Fatalf("end deliveries = %q, want one", ends)
	}
	if want := "Reason: " + reason + ". `relevo done shop` closes it. Branch "; !strings.Contains(ends[0], want) {
		t.Errorf("end delivery = %q, want it to carry %q", ends[0], want)
	}
	if strings.Contains(ends[0], "--resume") {
		t.Errorf("end delivery = %q names a resume that is always refused", ends[0])
	}
	rep, err := Status(context.Background(), rt)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	var next []string
	for _, r := range view.StatusLineRows(rep, baseTime) {
		if r.Name == "shop" && r.Next != nil {
			next = append(next, r.Next.Text)
		}
	}
	if want := "Resolve shop: " + reason + " -- `relevo done shop` closes it"; len(next) != 1 || next[0] != want {
		t.Errorf("next moves = %q, want %q alone", next, want)
	}
	if _, err := ChainDone(context.Background(), rt, "shop"); err != nil {
		t.Errorf("ChainDone = %v, want the named close to work", err)
	}
	if row := flowChainRow(t, rt); row.Status != "done" {
		t.Errorf("chain = %s after the close, want done", row.Status)
	}
}

// storedEnds is every end delivery shop's log holds.
func storedEnds(t *testing.T, rt Runtime) []string {
	t.Helper()
	entries, err := rt.Store.ReadLog("shop")
	if err != nil {
		t.Fatalf("ReadLog: %v", err)
	}
	var ends []string
	for _, e := range entries {
		if e.Kind == store.KindChain && e.Direction == store.DirToMasterMind {
			ends = append(ends, e.Payload)
		}
	}
	return ends
}

// TestStoredCustomChainOutlivesItsRunningCheck pins a custom chain an upgrade
// caught on a check: the check keeps running, and its close is what halts the
// chain at the round it would have sent.
func TestStoredCustomChainOutlivesItsRunningCheck(t *testing.T) {
	t.Parallel()

	rt, _ := chainRuntime(t)
	plantStored(t, rt, "custom-running")
	c := flowChainRow(t, rt)
	c.WorkflowJSON = bytes.Replace(c.WorkflowJSON, []byte(`"green":"done"`), []byte(`"green":"build"`), 1)
	st, err := chain.WorkflowState(c)
	if err != nil {
		t.Fatalf("WorkflowState: %v", err)
	}
	st.At, st.Awaiting = "check", workflow.Awaiting{Step: "check", Run: 1}
	if c.StateJSON, err = json.Marshal(st); err != nil {
		t.Fatal(err)
	}
	if err := rt.Store.WithLock(func(tx *store.Tx) error { return tx.ChainPut(c) }); err != nil {
		t.Fatalf("ChainPut: %v", err)
	}
	run := chainStartCheckForTest(t, rt, c, "check", "true")
	started := time.Unix(loadChainCheck(t, rt, run).StartedAt, 0)
	rt.Now = func() time.Time { return started.Add(time.Second) }

	tickChainChecks(context.Background(), rt)
	if row := flowChainRow(t, rt); row.Status != "running" {
		t.Fatalf("chain = %s (%q) with its check running, want running", row.Status, row.Reason)
	}
	chainGreenCheck(t, rt, "shop")
	row := flowChainRow(t, rt)
	if want := storedCustomRefusals["custom-running"]; row.Status != "halted" || row.Reason != want {
		t.Errorf("chain = %s (%q), want halted (%q)", row.Status, row.Reason, want)
	}
	if got := loadChainCheck(t, rt, run).Result; got != "pass" {
		t.Errorf("check result = %q, want pass", got)
	}
}

// TestStoredSplitChainHaltsOnTheTick pins a chain caught waiting on parallel
// steps: no round of its own is open, so only the tick can end it.
func TestStoredSplitChainHaltsOnTheTick(t *testing.T) {
	t.Parallel()

	rt, _ := chainRuntime(t)
	plantStored(t, rt, "split-named-default-running")
	tickChainChecks(context.Background(), rt)
	row := flowChainRow(t, rt)
	if want := storedCustomRefusals["split-named-default-running"]; row.Status != "halted" || row.Reason != want {
		t.Errorf("chain = %s (%q), want halted (%q)", row.Status, row.Reason, want)
	}
	assertStoredOffersOnlyDone(t, rt, row.Reason)
}

// TestStoredSplitChainStaysStoppedUnderAStaleTick pins a stop that lands
// between the tick's listing and its lock: the tick leaves the chain stopped and
// delivers no second end.
func TestStoredSplitChainStaysStoppedUnderAStaleTick(t *testing.T) {
	t.Parallel()

	rt, _ := chainRuntime(t)
	plantStored(t, rt, "split-named-default-running")
	listed := flowChainRow(t, rt)
	if _, err := ChainStop(context.Background(), rt, "shop"); err != nil {
		t.Fatalf("ChainStop: %v", err)
	}
	stopped := flowChainRow(t, rt)
	if stopped.Status != "stopped" {
		t.Fatalf("chain = %s after the stop, want stopped", stopped.Status)
	}
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		return chainAdvanceOneCheck(context.Background(), rt, tx, listed)
	}); err != nil {
		t.Fatalf("chainAdvanceOneCheck: %v", err)
	}
	if after := flowChainRow(t, rt); !reflect.DeepEqual(stopped, after) {
		t.Errorf("the stale tick changed the chain to %s (%q)", after.Status, after.Reason)
	}
	if ends := storedEnds(t, rt); len(ends) != 1 {
		t.Errorf("end deliveries = %q, want the stop's alone", ends)
	}
}

// TestTickLeavesARunnableChainOnAnUnknownStep pins that the tick ends only a
// chain whose definition cannot run: with no such reason to give, it halts
// nothing.
func TestTickLeavesARunnableChainOnAnUnknownStep(t *testing.T) {
	t.Parallel()

	rt, _ := chainRuntime(t)
	startedChain(t, rt, ChainOptions{})
	c := flowChainRow(t, rt)
	st, err := chain.WorkflowState(c)
	if err != nil {
		t.Fatalf("WorkflowState: %v", err)
	}
	st.Awaiting = workflow.Awaiting{Step: "nowhere"}
	if c.StateJSON, err = json.Marshal(st); err != nil {
		t.Fatal(err)
	}
	if err := rt.Store.WithLock(func(tx *store.Tx) error { return tx.ChainPut(c) }); err != nil {
		t.Fatalf("ChainPut: %v", err)
	}
	tickChainChecks(context.Background(), rt)
	if row := flowChainRow(t, rt); row.Status != "running" {
		t.Errorf("chain = %s (%q), want it left running", row.Status, row.Reason)
	}
}

// TestStoredCustomChainStillStops pins that a person can end a custom chain
// that is still running.
func TestStoredCustomChainStillStops(t *testing.T) {
	t.Parallel()

	rt, _ := chainRuntime(t)
	plantStored(t, rt, "custom-running")
	flowAdvance(t, rt, workflow.Event{Kind: workflow.EventStopped, Step: "build", Member: "builder", Round: 1})
	if row := flowChainRow(t, rt); row.Status != "stopped" {
		t.Errorf("chain = %s (%q), want stopped", row.Status, row.Reason)
	}
}

// TestChainTraceRefusesARowThatIsNoEvent pins the end of the trace's
// tolerance: an unknown move shows, a row that is no event at all does not.
func TestChainTraceRefusesARowThatIsNoEvent(t *testing.T) {
	t.Parallel()

	for _, row := range [][2]string{{"[]", "{}"}, {"{}", "[]"}} {
		if ev, err := chainTraceEvent(1, baseTime, "", "build", "shop", 1, 1, row[0], row[1], ""); err == nil {
			t.Errorf("chainTraceEvent(%v) = %+v, want an error", row, ev)
		}
	}
}
