package relevo

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// workflowOpsSource is a workflow that names no actor, so a test about the
// section's bookkeeping never has to build a registry.
const workflowOpsSource = `name: custom
# keep this comment
params: { scan: true }
start: gate
steps:
  gate: { when: "{{params.scan}}", on: { true: done, false: done } }
`

// workflowOpsOtherSource is a second saved workflow under another name, so a
// test can prove a removal or an overwrite leaves the rest alone.
const workflowOpsOtherSource = `name: other
params: { gate: true }
start: gate
steps:
  gate: { when: "{{params.gate}}", on: { true: done, false: done } }
`

// writeOpsWorkflow writes body to a workflow file in a fresh temp dir and
// returns the path.
func writeOpsWorkflow(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "workflow.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write workflow: %v", err)
	}
	return path
}

// workflowStore is a config store over a fresh database, so a workflow-ops
// test runs the real section bookkeeping without a harness or a real config.
func workflowStore(t *testing.T) *config.Store {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "relevo.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return config.Open(d)
}

func opsRuntime(t *testing.T) Runtime {
	t.Helper()
	return Runtime{Config: workflowStore(t)}
}

func TestWorkflowAddRefusesExistingWithoutReplace(t *testing.T) {
	rt := opsRuntime(t)
	path := writeOpsWorkflow(t, workflowOpsSource)
	if _, err := WorkflowAdd(rt, path, false, false); err != nil {
		t.Fatalf("first add: %v", err)
	}

	_, err := WorkflowAdd(rt, path, false, false)
	if !errors.Is(err, ErrWorkflowSaved) {
		t.Fatalf("second add without --replace: %v, want ErrWorkflowSaved", err)
	}
	if !strings.Contains(err.Error(), "--replace") {
		t.Errorf("error = %q, want it to name --replace", err)
	}

	if _, err := WorkflowAdd(rt, path, true, false); err != nil {
		t.Fatalf("add --replace: %v", err)
	}
}

func TestWorkflowAddRefusesShippedNameWithoutForce(t *testing.T) {
	rt := opsRuntime(t)
	body := strings.Replace(workflowOpsSource, "name: custom", "name: default", 1)
	path := writeOpsWorkflow(t, body)

	_, err := WorkflowAdd(rt, path, false, false)
	if !errors.Is(err, ErrWorkflowShipped) {
		t.Fatalf("add of the shipped name without --force: %v, want ErrWorkflowShipped", err)
	}
	if !strings.Contains(err.Error(), "--force") {
		t.Errorf("error = %q, want it to name --force", err)
	}

	if _, err := WorkflowAdd(rt, path, false, true); err != nil {
		t.Fatalf("add --force: %v", err)
	}
	if _, ok := loadWorkflowsOrFail(t, rt)["default"]; !ok {
		t.Error("the forced add did not shadow the shipped name")
	}
}

func TestWorkflowAddRefusesAnInvalidWorkflowWithEveryProblem(t *testing.T) {
	path := writeOpsWorkflow(t, `name: broken
start: ghost
steps:
  build: { run: nobody, on: { done: done } }
`)

	_, err := WorkflowAdd(opsRuntime(t), path, false, false)
	if !errors.Is(err, ErrWorkflowInvalid) {
		t.Fatalf("add of an invalid workflow: %v, want ErrWorkflowInvalid", err)
	}
	if !strings.Contains(err.Error(), "ghost") || !strings.Contains(err.Error(), "; ") || !strings.Contains(err.Error(), "nobody") {
		t.Errorf("error = %q, want both problems joined by a semicolon", err)
	}
}

func TestWorkflowRemoveRefusesShipped(t *testing.T) {
	rt := opsRuntime(t)

	err := WorkflowRemove(rt, workflow.Default().Name)
	if !errors.Is(err, ErrWorkflowNotSaved) {
		t.Fatalf("removing the shipped workflow: %v, want ErrWorkflowNotSaved", err)
	}
	if err.Error() == "" {
		t.Error("the refusal carries no message")
	}
}

func TestWorkflowRemoveDropsOnlyTheNamedWorkflow(t *testing.T) {
	rt := opsRuntime(t)
	for _, src := range []string{workflowOpsSource, workflowOpsOtherSource} {
		if _, err := WorkflowAdd(rt, writeOpsWorkflow(t, src), false, false); err != nil {
			t.Fatalf("add: %v", err)
		}
	}

	if err := WorkflowRemove(rt, "custom"); err != nil {
		t.Fatalf("WorkflowRemove: %v", err)
	}
	saved := loadWorkflowsOrFail(t, rt)
	if _, ok := saved["custom"]; ok {
		t.Error("the named workflow is still saved")
	}
	if _, ok := saved["other"]; !ok {
		t.Error("removing one workflow dropped another")
	}
}

func TestWorkflowSourceReportsShippedAndSaved(t *testing.T) {
	rt := opsRuntime(t)
	if _, err := WorkflowAdd(rt, writeOpsWorkflow(t, workflowOpsSource), false, false); err != nil {
		t.Fatalf("add: %v", err)
	}

	source, shipped, err := WorkflowSource(rt, "custom")
	if err != nil {
		t.Fatalf("WorkflowSource(saved): %v", err)
	}
	if shipped {
		t.Error("a saved workflow reports shipped")
	}
	if !strings.Contains(source, "# keep this comment") {
		t.Errorf("source = %q, want the user's comments kept", source)
	}

	if _, shipped, err := WorkflowSource(rt, workflow.Default().Name); err != nil || !shipped {
		t.Errorf("WorkflowSource(shipped) = (_, %v, %v), want (_, true, nil)", shipped, err)
	}
	if _, _, err := WorkflowSource(rt, "no-such-workflow"); !errors.Is(err, ErrWorkflowNotSaved) {
		t.Errorf("WorkflowSource(unknown) error = %v, want ErrWorkflowNotSaved", err)
	}
}

// TestWorkflowSourcePrefersSavedOverShippedName pins the shadowing case: a
// workflow saved over the shipped name is a saved workflow, so its own source
// is what a caller gets. It is the regression the unconditional shipped-name
// short-circuit in WorkflowSource introduced, and the mutation is to put that
// short-circuit back in front of the saved lookup.
func TestWorkflowSourcePrefersSavedOverShippedName(t *testing.T) {
	rt := opsRuntime(t)
	body := strings.Replace(workflowOpsSource, "name: custom", "name: default", 1)
	if _, err := WorkflowAdd(rt, writeOpsWorkflow(t, body), false, true); err != nil {
		t.Fatalf("add --force over the shipped name: %v", err)
	}

	source, shipped, err := WorkflowSource(rt, workflow.Default().Name)
	if err != nil {
		t.Fatalf("WorkflowSource(shadowed) error = %v, want nil", err)
	}
	if shipped {
		t.Error("a workflow shadowing the shipped name reports shipped")
	}
	if !strings.Contains(source, "# keep this comment") {
		t.Errorf("source = %q, want the shadowing workflow's own comments", source)
	}
}

// TestWorkflowValidateProblemsMatchesCLIText pins the order and the wording of
// the problems, which is what the CLI joins into one config_invalid message.
func TestWorkflowValidateProblemsMatchesCLIText(t *testing.T) {
	def, err := workflow.Parse([]byte(`name: broken
start: ghost
steps:
  build: { run: nobody, on: { done: done } }
`))
	if err != nil {
		t.Fatalf("workflow.Parse: %v", err)
	}

	problems := WorkflowValidateProblems(Runtime{}, def)
	if len(problems) < 2 {
		t.Fatalf("problems = %v, want at least two", problems)
	}
	want := []string{
		"rule 1: start \"ghost\" is not a step",
		"step build: rule 2: run names unknown actor \"nobody\"",
	}
	for i, w := range want {
		if !strings.HasPrefix(problems[i], w) {
			t.Errorf("problem %d = %q, want it to start %q", i, problems[i], w)
		}
	}
}

// loadWorkflowsOrFail is the tests' own read of the section, so an assertion
// about what was written does not go through the code under test.
func loadWorkflowsOrFail(t *testing.T, rt Runtime) map[string]config.StoredWorkflow {
	t.Helper()
	L, err := rt.Config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return L.Workflows
}

// TestWorkflowNameProblem pins the line the edit loop reopens a renamed source
// with.
func TestWorkflowNameProblem(t *testing.T) {
	got := WorkflowNameProblem("other", "fix-first")
	want := `# workflow name "other" does not match "fix-first"`
	if got != want {
		t.Errorf("WorkflowNameProblem = %q, want %q", got, want)
	}
}
