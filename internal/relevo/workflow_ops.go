package relevo

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// The classes a workflow operation fails with. Each is a distinct class rather
// than one "workflow failed" error, so the CLI maps each to its own exit code.
var (
	// ErrWorkflowShipped says the name is the shipped workflow's, so saving
	// over it shadows a workflow that cannot be replaced.
	ErrWorkflowShipped = errors.New("workflow is shipped")
	// ErrWorkflowSaved says a saved workflow already holds the name, so saving
	// again would replace one the user still has.
	ErrWorkflowSaved = errors.New("workflow is already saved")
	// ErrWorkflowNotSaved says nothing is saved under that name.
	ErrWorkflowNotSaved = errors.New("workflow is not saved")
	// ErrWorkflowSource says the source could not be read, parsed, or carried a
	// file: seed that could not be embedded.
	ErrWorkflowSource = errors.New("workflow source is unusable")
	// ErrWorkflowInvalid says the definition breaks a rule of the format.
	ErrWorkflowInvalid = errors.New("workflow is not valid")
	// ErrWorkflowStore says the config store could not be read or refused the
	// write.
	ErrWorkflowStore = errors.New("workflows section is unavailable")
	// ErrWorkflowEncode says the workflows section could not be rendered.
	ErrWorkflowEncode = errors.New("workflows section cannot be encoded")
)

// workflowError is the one failure the workflow operations return: the class a
// caller maps to its own vocabulary and the whole message to show, complete, so
// a caller renders it verbatim.
type workflowError struct {
	class error
	text  string
}

func (e *workflowError) Error() string { return e.text }

// Unwrap yields the class, so errors.Is reaches it through the message.
func (e *workflowError) Unwrap() error { return e.class }

func workflowErrorf(class error, format string, args ...any) error {
	return &workflowError{class: class, text: fmt.Sprintf(format, args...)}
}

// WorkflowNameProblem is the problem line the edit loop reopens with when the
// edited source names a workflow other than the one being edited.
func WorkflowNameProblem(got, want string) string {
	return fmt.Sprintf("# workflow name %q does not match %q", got, want)
}

// WorkflowSource returns a workflow's source text as the user wrote it. The
// saved workflows are consulted first, so a workflow that shadows the shipped
// name serves its own source. The shipped workflow has no source to show,
// because it ships as a parsed definition and ResolveWorkflow has no text for
// it, so an unsaved shipped name reports shipped with empty text and the caller
// renders the definition instead.
func WorkflowSource(rt Runtime, name string) (string, bool, error) {
	saved, err := loadWorkflows(rt)
	if err != nil {
		return "", false, err
	}
	if w, ok := saved[name]; ok {
		return w.Source, false, nil
	}
	if name == workflow.Default().Name {
		return "", true, nil
	}
	return "", false, workflowErrorf(ErrWorkflowNotSaved, "workflow %q is not saved", name)
}

// WorkflowAdd reads path, validates the workflow it holds against the actors
// this machine has, and saves its source beside the definition. file: seeds are
// embedded relative to the file, so the file itself is not needed again. It
// returns the name it stored. replace allows a saved workflow of the same name
// to be overwritten, and force allows the name to shadow the shipped one;
// neither implies the other.
func WorkflowAdd(rt Runtime, path string, replace, force bool) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", workflowErrorf(ErrWorkflowSource, "workflow add: %v", err)
	}
	def, err := workflow.Parse(raw)
	if err != nil {
		return "", workflowErrorf(ErrWorkflowSource, "%v", err)
	}
	if err := checkWorkflowName(rt, def.Name, replace, force); err != nil {
		return "", err
	}
	embedded, err := resolve.EmbedFileSeeds(def, filepath.Dir(path))
	if err != nil {
		return "", workflowErrorf(ErrWorkflowSource, "%v", err)
	}
	if problems := WorkflowValidateProblems(rt, embedded); len(problems) > 0 {
		return "", workflowErrorf(ErrWorkflowInvalid, "%s", strings.Join(problems, "; "))
	}
	if err := WorkflowSave(rt, embedded.Name, raw, embedded, "config workflow add "+embedded.Name); err != nil {
		return "", err
	}
	return embedded.Name, nil
}

// WorkflowRemove drops a saved workflow, leaving the rest of the section in
// place. A shipped workflow is refused along with an unknown one: it is not
// saved, so there is nothing here that could remove it. A saved workflow that
// shadows the shipped one is not refused: removing it is how the shadow goes
// away.
func WorkflowRemove(rt Runtime, name string) error {
	saved, err := loadWorkflows(rt)
	if err != nil {
		return err
	}
	if _, ok := saved[name]; !ok {
		return workflowErrorf(ErrWorkflowNotSaved, "workflow %q is not saved", name)
	}

	next := make(map[string]config.StoredWorkflow, len(saved)-1)
	for key, w := range saved {
		if key != name {
			next[key] = w
		}
	}
	return writeWorkflows(rt, "config workflow rm "+name, next)
}

// WorkflowSave stores name's source and definition, leaving every other saved
// workflow in place.
func WorkflowSave(rt Runtime, name string, source []byte, def workflow.Definition, message string) error {
	saved, err := loadWorkflows(rt)
	if err != nil {
		return err
	}
	next := make(map[string]config.StoredWorkflow, len(saved)+1)
	for key, w := range saved {
		next[key] = w
	}
	next[name] = config.StoredWorkflow{Source: string(source), Definition: def}
	return writeWorkflows(rt, message, next)
}

// WorkflowDefinition returns the parsed definition of a saved workflow: the
// source with its file: seeds already replaced by the contents they named when
// the workflow was saved. A shipped workflow is refused with
// ErrWorkflowNotSaved: a caller asking for a saved one wants the saved one and
// nothing else, and a caller that wants the shipped definition asks
// workflow.Default for it.
func WorkflowDefinition(rt Runtime, name string) (workflow.Definition, error) {
	saved, err := loadWorkflows(rt)
	if err != nil {
		return workflow.Definition{}, err
	}
	w, ok := saved[name]
	if !ok {
		return workflow.Definition{}, workflowErrorf(ErrWorkflowNotSaved, "workflow %q is not saved", name)
	}
	return w.Definition, nil
}

// WorkflowValidateProblems runs the full format and rule checks against the
// actors this machine has, and returns one rendered line per failure in the
// order the rules report them. It returns the problems rather than a joined
// error so a caller can show them inline. Given is nil, so a rule about the chain's
// inputs is left to chain start.
func WorkflowValidateProblems(rt Runtime, def workflow.Definition) []string {
	env := workflow.Env{
		Actors: rt.RoleRegistry().WorkflowActors(),
		Given:  nil,
		Seeds:  workflow.ShippedSeeds(),
		Workflow: func(name string) (workflow.Definition, bool) {
			d, _, err := resolve.ResolveWorkflow(rt.Config, name)
			return d, err == nil
		},
	}
	problems := workflow.Validate(def, env)
	if len(problems) == 0 {
		return nil
	}
	out := make([]string, 0, len(problems))
	for _, p := range problems {
		out = append(out, p.String())
	}
	return out
}

// checkWorkflowName refuses a name that is shipped, or already saved, unless the
// caller asked for the one flag that allows it.
func checkWorkflowName(rt Runtime, name string, replace, force bool) error {
	if name == workflow.Default().Name && !force {
		return workflowErrorf(ErrWorkflowShipped, "workflow %q is shipped; pass --force to shadow it", name)
	}
	saved, err := loadWorkflows(rt)
	if err != nil {
		return err
	}
	if _, ok := saved[name]; ok && !replace {
		return workflowErrorf(ErrWorkflowSaved, "workflow %q is already saved; pass --replace to overwrite it", name)
	}
	return nil
}

// loadWorkflows reads the saved workflows. A runtime with no config store has
// none, which is the same answer as a machine that has saved nothing.
func loadWorkflows(rt Runtime) (map[string]config.StoredWorkflow, error) {
	if rt.Config == nil {
		return map[string]config.StoredWorkflow{}, nil
	}
	L, err := rt.Config.Load()
	if err != nil {
		return nil, workflowErrorf(ErrWorkflowStore, "%v", err)
	}
	if L.Workflows == nil {
		return map[string]config.StoredWorkflow{}, nil
	}
	return L.Workflows, nil
}

// writeWorkflows stores the whole workflows section as one revision recorded
// under the cli actor. The section is rendered whole rather than patched, so a
// removal and an overwrite are the same write.
func writeWorkflows(rt Runtime, message string, next map[string]config.StoredWorkflow) error {
	body, err := config.EncodeWorkflows(next)
	if err != nil {
		return workflowErrorf(ErrWorkflowEncode, "%v", err)
	}
	if rt.Config == nil {
		return workflowErrorf(ErrWorkflowStore, "no config store")
	}
	if _, err := rt.Config.As("cli", message).Put(config.Workflows, body); err != nil {
		return workflowErrorf(ErrWorkflowStore, "%v", err)
	}
	return nil
}
