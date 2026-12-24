package chain

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// WorkflowDef decodes a chain's stored workflow definition. The stored
// form is the workflow package's own JSON, so it is read back through its
// parser, which owns the step and target shapes.
func WorkflowDef(c db.ChainRow) (workflow.Definition, error) {
	if len(c.WorkflowJSON) == 0 {
		return workflow.Definition{}, fmt.Errorf("chain %s carries no workflow", c.Name)
	}
	def, err := workflow.Parse(c.WorkflowJSON)
	if err != nil {
		return workflow.Definition{}, fmt.Errorf("chain %s workflow: %w", c.Name, err)
	}
	return def, nil
}

// CannotRun says why a chain's stored definition cannot take another step, or ""
// when it can. A row with no definition is one the engine has yet to convert,
// and it converts onto the shipped default.
func CannotRun(c db.ChainRow) string {
	if len(c.WorkflowJSON) == 0 {
		return ""
	}
	if why := workflow.CannotRun(c.WorkflowJSON); why != "" {
		return why + startNewChain
	}
	return ""
}

// startNewChain ends the reason of a chain that cannot run again. It is also
// how a machine recognises such a halt on a chain a server runs, so the
// sentence written and the sentence read are one constant.
const startNewChain = "; start a new chain"

// CannotResume reports whether a resume of c is always refused. The server
// answers for a chain it runs and may be of another release, so there only the
// reason it halted with tells, never this release's reading of the definition.
// Only the reason's first line is read: a failed check's log tail follows it and
// can hold any text.
func CannotResume(c db.ChainRow) bool {
	if OnServer(c) {
		first, _, _ := strings.Cut(c.Reason, "\n")
		return strings.HasSuffix(first, startNewChain)
	}
	return CannotRun(c) != ""
}

func WorkflowState(c db.ChainRow) (workflow.State, error) {
	var st workflow.State
	if len(c.StateJSON) == 0 {
		return st, fmt.Errorf("chain %s has no engine state", c.Name)
	}
	if err := json.Unmarshal(c.StateJSON, &st); err != nil {
		return workflow.State{}, fmt.Errorf("chain %s state: %w", c.Name, err)
	}
	return st, nil
}

// FlowActorMatch reports whether a stored actor names the actor a
// workflow's run step asked for. A builder binding stores no role word, so an
// empty stored actor matches the builder.
func FlowActorMatch(stored, actor string) bool {
	return FlowActorName(stored) == actor
}

// FlowActorName is the actor a stored chain-member role names.
func FlowActorName(stored string) string {
	if stored == "" {
		return "builder"
	}
	return stored
}
