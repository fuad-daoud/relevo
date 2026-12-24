package workflow

import (
	"strings"
	"testing"
)

// haltedRun is a stopped or halted state on a run step, with its reason set.
func haltedRun(step, member string, round int) State {
	s := awaitingRun(step, member, round)
	s.Status = StatusHalted
	s.Reason = "halted"
	return s
}

func TestResumeReentersTheHaltedStep(t *testing.T) {
	def := tdef("a", map[string]Step{
		"a": {Run: "builder", On: map[string]Target{"done": StepTarget("b")}},
		"b": {Run: "builder"},
	})
	s := haltedRun("a", "builder", 1)
	got, actions, err := Resume(def, s, ResumeOpts{})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got.Status != StatusRunning || got.Reason != "" {
		t.Fatalf("status %q reason %q", got.Status, got.Reason)
	}
	if got.At != "a" {
		t.Fatalf("at = %q", got.At)
	}
	if a := only(t, actions); a.Kind != ActionSend || a.Step != "a" || a.Actor != "builder" {
		t.Fatalf("action = %+v", a)
	}
}

func TestResumeResetsTheReenteredStepsBudget(t *testing.T) {
	def := tdef("correct", map[string]Step{
		"plans": {ForEach: "plans", On: map[string]Target{"next": StepTarget("correct"), "empty": StepTarget("correct")}},
		"correct": {Run: "planner",
			Budget: &Budget{Max: Limit{Count: 3}, Per: Per{Steps: []string{"plans"}}, Then: HaltTarget("too many corrections")},
			On:     map[string]Target{"done": StepTarget("build")}},
		"build": {Run: "builder"},
	})
	s := haltedRun("correct", "planner", 4)
	s.Reason = "too many corrections"
	s.Visits["correct"] = 4
	got, actions, err := Resume(def, s, ResumeOpts{})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if a := only(t, actions); a.Kind != ActionSend || a.Step != "correct" || a.Actor != "planner" {
		t.Fatalf("action = %+v", a)
	}
	if got.Status != StatusRunning {
		t.Fatalf("status = %q", got.Status)
	}
	if got.Visits["correct"] != 1 {
		t.Fatalf("visits = %d, want 1", got.Visits["correct"])
	}
}

func TestResumeFromAnotherStep(t *testing.T) {
	def := tdef("a", map[string]Step{
		"a": {Run: "builder", On: map[string]Target{"done": StepTarget("b")}},
		"b": {Run: "reviewer"},
	})
	got, actions, err := Resume(def, haltedRun("a", "builder", 1), ResumeOpts{From: "b"})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got.At != "b" {
		t.Fatalf("at = %q", got.At)
	}
	if a := only(t, actions); a.Kind != ActionSend || a.Step != "b" || a.Actor != "reviewer" {
		t.Fatalf("action = %+v", a)
	}
}

func TestResumeFromAnUnknownStepErrors(t *testing.T) {
	def := tdef("a", map[string]Step{"a": {Run: "builder"}})
	if got := ResumeTargets(def); len(got) != 1 || got[0] != "a" {
		t.Fatalf("targets = %v", got)
	}
	_, _, err := Resume(def, haltedRun("a", "builder", 1), ResumeOpts{From: "nope"})
	if err == nil {
		t.Fatalf("want an error for an unknown step")
	}
	if !strings.Contains(err.Error(), "nope") || !strings.Contains(err.Error(), "a") {
		t.Fatalf("error = %v", err)
	}
}

func TestResumeTreatsANewerManualRoundAsTheClose(t *testing.T) {
	def := tdef("review", map[string]Step{
		"review":  {Run: "reviewer", On: map[string]Target{"verdict=pass": DoneTarget(), "verdict=changes": StepTarget("correct")}},
		"correct": {Run: "planner"},
	})
	s := haltedRun("review", "reviewer", 2)
	closed := Event{Kind: EventStepClosed, Step: "review", Member: "reviewer", Round: 3, Status: "done",
		Outcomes: map[string]string{"verdict": "changes"}}
	got, actions, err := Resume(def, s, ResumeOpts{Closed: &closed})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got.Status != StatusRunning {
		t.Fatalf("status = %q", got.Status)
	}
	if r := got.Results["review"]; r.Round != 3 || r.Status != "done" {
		t.Fatalf("recorded = %+v", r)
	}
	if a := only(t, actions); a.Kind != ActionSend || a.Step != "correct" {
		t.Fatalf("action = %+v", a)
	}
}

func TestResumeNewerManualCloseClearsTheHaltReason(t *testing.T) {
	def := tdef("review", map[string]Step{
		"review":  {Run: "reviewer", On: map[string]Target{"verdict=pass": DoneTarget(), "verdict=changes": StepTarget("correct")}},
		"correct": {Run: "planner"},
	})
	s := haltedRun("review", "reviewer", 2)
	closed := Event{Kind: EventStepClosed, Step: "review", Member: "reviewer", Round: 3, Status: "done",
		Outcomes: map[string]string{"verdict": "changes"}}
	got, actions, err := Resume(def, s, ResumeOpts{Closed: &closed})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got.Status != StatusRunning || got.Reason != "" {
		t.Fatalf("status %q reason %q, want running with no reason", got.Status, got.Reason)
	}
	if a := only(t, actions); a.Kind != ActionSend || a.Step != "correct" {
		t.Fatalf("action = %+v", a)
	}
}

func TestResumeManualCloseToDoneClearsTheHaltReason(t *testing.T) {
	def := tdef("review", map[string]Step{
		"review":  {Run: "reviewer", On: map[string]Target{"verdict=pass": DoneTarget(), "verdict=changes": StepTarget("correct")}},
		"correct": {Run: "planner"},
	})
	s := haltedRun("review", "reviewer", 2)
	closed := Event{Kind: EventStepClosed, Step: "review", Member: "reviewer", Round: 3, Status: "done",
		Outcomes: map[string]string{"verdict": "pass"}}
	got, actions, err := Resume(def, s, ResumeOpts{Closed: &closed})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got.Status != StatusDone || got.Reason != "" {
		t.Fatalf("status %q reason %q, want done with no reason", got.Status, got.Reason)
	}
	if a := only(t, actions); a.Kind != ActionFinish {
		t.Fatalf("action = %+v", a)
	}
}

func TestResumeRejectsAnOlderOrForeignClose(t *testing.T) {
	def := tdef("review", map[string]Step{
		"review":  {Run: "reviewer", On: map[string]Target{"done": DoneTarget()}},
		"correct": {Run: "planner"},
	})
	base := func() State { return haltedRun("review", "reviewer", 2) }
	cases := []struct {
		name   string
		from   string
		closed Event
	}{
		{"older round", "", Event{Kind: EventStepClosed, Step: "review", Member: "reviewer", Round: 2}},
		{"foreign member", "", Event{Kind: EventStepClosed, Step: "review", Member: "someone-else", Round: 3}},
		{"another step", "", Event{Kind: EventStepClosed, Step: "correct", Member: "reviewer", Round: 3}},
		{"with a from", "review", Event{Kind: EventStepClosed, Step: "review", Member: "reviewer", Round: 3}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			closed := tc.closed
			if _, _, err := Resume(def, base(), ResumeOpts{From: tc.from, Closed: &closed}); err == nil {
				t.Fatalf("want an error")
			}
		})
	}
}

func TestResumeStoppedResendsTheSameStep(t *testing.T) {
	def := tdef("b", map[string]Step{
		"b": {Run: "builder", On: map[string]Target{"done": DoneTarget()}},
	})
	s := awaitingRun("b", "builder", 2)
	s.Status = StatusStopped
	got, actions, err := Resume(def, s, ResumeOpts{})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got.Status != StatusRunning {
		t.Fatalf("status = %q", got.Status)
	}
	if a := only(t, actions); a.Kind != ActionSend || a.Step != "b" || a.Actor != "builder" {
		t.Fatalf("action = %+v", a)
	}
}

func TestResumeRefusesRunningAndDone(t *testing.T) {
	def := tdef("a", map[string]Step{"a": {Run: "builder"}})
	for _, status := range []Status{StatusRunning, StatusDone} {
		s := runningState()
		s.Status = status
		s.At = "a"
		if _, _, err := Resume(def, s, ResumeOpts{}); err == nil {
			t.Fatalf("%s: want an error", status)
		}
	}
}

func TestCurrentReportsPositionOfTotal(t *testing.T) {
	s := runningState()
	s.Iter["plans"] = Iter{Index: 1, Items: []string{"a", "b", "c"}}
	item, pos, total, ok := Current(s, "plans")
	if !ok || item != "b" || pos != 2 || total != 3 {
		t.Fatalf("current = %q %d/%d ok=%v", item, pos, total, ok)
	}
	if _, _, _, ok := Current(s, "other"); ok {
		t.Fatalf("an unknown for-each should not be ok")
	}
	s.Iter["plans"] = Iter{Index: -1, Items: []string{"a"}}
	if item, pos, _, ok := Current(s, "plans"); ok || pos != 0 || item != "" {
		t.Fatalf("between items: %q %d ok=%v", item, pos, ok)
	}
}

func TestResumeSameRoundCloseNeedsItsFlag(t *testing.T) {
	def := tdef("review", map[string]Step{
		"review": {Run: "reviewer", On: map[string]Target{"done": DoneTarget()}},
	})
	same := Event{Kind: EventStepClosed, Step: "review", Member: "reviewer", Round: 2, Status: "done"}

	if _, _, err := Resume(def, haltedRun("review", "reviewer", 2), ResumeOpts{Closed: &same}); err == nil {
		t.Fatal("an equal-round close without SameRound was accepted")
	}
	got, _, err := Resume(def, haltedRun("review", "reviewer", 2), ResumeOpts{Closed: &same, SameRound: true})
	if err != nil {
		t.Fatalf("same-round close: %v", err)
	}
	if got.Status != StatusDone {
		t.Errorf("status = %q, want done", got.Status)
	}
	newer := same
	newer.Round = 3
	if _, _, err := Resume(def, haltedRun("review", "reviewer", 2), ResumeOpts{Closed: &newer, SameRound: true}); err == nil {
		t.Error("SameRound accepted a newer round")
	}
}

func TestResumeFeedsTheCloseOfTheAwaitedCheck(t *testing.T) {
	def := tdef("check", map[string]Step{
		"check": {Check: "true", On: map[string]Target{"green": DoneTarget(), "red": HaltTarget("red")}},
	})
	halted := haltedRun("check", "", 0)
	halted.Awaiting = Awaiting{Step: "check", Run: 2}
	halted.Reason = "something"
	closed := Event{Kind: EventCheckClosed, Step: "check", Run: 2, Result: "green"}

	got, _, err := Resume(def, halted, ResumeOpts{Closed: &closed, SameRound: true})
	if err != nil || got.Status != StatusDone || got.Reason != "" {
		t.Errorf("Resume = %s (%q), %v, want done", got.Status, got.Reason, err)
	}
	if _, _, err := Resume(def, halted, ResumeOpts{Closed: &closed}); err == nil {
		t.Error("a check's close without SameRound was accepted")
	}
	closed.Run = 1
	if _, _, err := Resume(def, halted, ResumeOpts{Closed: &closed, SameRound: true}); err == nil {
		t.Error("the close of another run was accepted")
	}
}

// TestAwaitedActionIsTheOneThatLedThere: a chain that was broken off in a start makes it
// from its state alone.
func TestAwaitedActionIsTheOneThatLedThere(t *testing.T) {
	def := tdef("build", map[string]Step{
		"build": {Run: "builder", Seed: "go", On: map[string]Target{"done": StepTarget("check")}},
		"check": {Check: "make check", On: map[string]Target{"green": StepTarget("clean"), "red": HaltTarget("red")}},
		"clean": {Cleanup: "make clean", On: map[string]Target{"done": DoneTarget()}},
	})
	for _, step := range []string{"build", "check", "clean"} {
		state, acts, err := Resume(def, haltedRun("build", "", 0), ResumeOpts{From: step})
		if err != nil || len(acts) != 1 {
			t.Fatalf("Resume from %s = %v, %v", step, acts, err)
		}
		if act, ok := AwaitedAction(def, state); !ok || act != acts[0] {
			t.Errorf("AwaitedAction at %s = %+v, %t, want %+v", step, act, ok, acts[0])
		}
	}
	if act, ok := AwaitedAction(def, State{Awaiting: Awaiting{Step: "gone"}}); ok {
		t.Errorf("AwaitedAction = %+v for a step the workflow has not", act)
	}
}
