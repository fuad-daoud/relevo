package chain

import (
	"encoding/json"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

func TestWorkflowDefReadsTheStoredDefinition(t *testing.T) {
	t.Parallel()

	raw, err := json.Marshal(workflow.Default())
	if err != nil {
		t.Fatal(err)
	}
	def, err := WorkflowDef(db.ChainRow{Name: "c", WorkflowJSON: raw})
	if err != nil || def.Name != workflow.Default().Name {
		t.Fatalf("WorkflowDef = %q, %v; want the default", def.Name, err)
	}
	if _, err := WorkflowDef(db.ChainRow{Name: "c"}); err == nil || err.Error() != "chain c carries no workflow" {
		t.Errorf("empty: %v", err)
	}
	if _, err := WorkflowDef(db.ChainRow{Name: "c", WorkflowJSON: []byte("{")}); err == nil {
		t.Error("malformed: nil error")
	}
}

func TestWorkflowStateDecodesTheEngineState(t *testing.T) {
	t.Parallel()

	raw, err := json.Marshal(workflow.State{Awaiting: workflow.Awaiting{Member: "builder", Round: 2}})
	if err != nil {
		t.Fatal(err)
	}
	st, err := WorkflowState(db.ChainRow{Name: "c", StateJSON: raw})
	if err != nil || st.Awaiting.Member != "builder" || st.Awaiting.Round != 2 {
		t.Fatalf("WorkflowState = %+v, %v", st.Awaiting, err)
	}
	if _, err := WorkflowState(db.ChainRow{Name: "c"}); err == nil || err.Error() != "chain c has no engine state" {
		t.Errorf("empty: %v", err)
	}
	if _, err := WorkflowState(db.ChainRow{Name: "c", StateJSON: []byte("[")}); err == nil {
		t.Error("malformed: nil error")
	}
}

func TestFlowActorMatchTakesAnEmptyRoleAsTheBuilder(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		stored, actor string
		want          bool
	}{
		{"", "builder", true},
		{"builder", "builder", true},
		{"reviewer", "reviewer", true},
		{"", "reviewer", false},
		{"reviewer", "builder", false},
	} {
		if got := FlowActorMatch(tc.stored, tc.actor); got != tc.want {
			t.Errorf("FlowActorMatch(%q, %q) = %v, want %v", tc.stored, tc.actor, got, tc.want)
		}
	}
}

func TestCannotRunTellsAStoredChainToStartAnew(t *testing.T) {
	t.Parallel()

	def := workflow.Default()
	shipped, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	def.Name = "my-own"
	custom, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, want string
		stored     []byte
	}{
		{"no definition yet", "", nil},
		{"shipped", "", shipped},
		{"custom", `workflow "my-own" is a custom one, which relevo no longer runs; start a new chain`, custom},
	} {
		if got := CannotRun(db.ChainRow{Name: "c", WorkflowJSON: tc.stored}); got != tc.want {
			t.Errorf("%s: CannotRun = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestCannotResumeLeavesAServersChainToTheServer(t *testing.T) {
	t.Parallel()

	def := workflow.Default()
	shipped, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	def.Name = "my-own"
	custom, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	newer := []byte(`{"name":"default","a_later_part":1}`)
	refused := CannotRun(db.ChainRow{WorkflowJSON: custom})
	for _, tc := range []struct {
		name, server, reason string
		stored               []byte
		want                 bool
	}{
		{"custom here", "", "builder halted", custom, true},
		{"shipped here", "", "builder halted", shipped, false},
		{"custom, the server refused it", "zen", refused, custom, true},
		{"custom, the server refused it after a red check", "zen", refused + "\nLast 1 lines of the check's log:\nFAIL", custom, true},
		{"custom, the server halted for another reason", "zen", "builder halted", custom, false},
		{"shipped by a later release", "zen", "builder halted", newer, false},
		{"shipped, the words only in a check's log", "zen", "check is red\n" + refused, shipped, false},
	} {
		if got := CannotResume(db.ChainRow{Name: "c", Server: tc.server, Reason: tc.reason, WorkflowJSON: tc.stored}); got != tc.want {
			t.Errorf("%s: CannotResume = %v, want %v", tc.name, got, tc.want)
		}
	}
}
