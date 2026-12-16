package relevo

import (
	"context"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/view"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

var updateChainGolden = flag.Bool("update", false, "rewrite the shipped chains' golden files")

// shippedRun drives one shipped chain through its real members and checks and
// writes down all a person or a runner sees of it: every prompt, every status
// line, the end delivery and the trace.
type shippedRun struct {
	t   *testing.T
	rt  Runtime
	out strings.Builder
	// answers are what each step ends with, in visit order; a step with none
	// left ends well, so a test names only what goes wrong.
	answers map[string][]string
	// delivered counts the end deliveries already written down.
	delivered int
}

// shippedTmp matches the test's own directories, which differ on every run.
var shippedTmp = regexp.MustCompile(`/[^\s"'` + "`" + `]*/Test[^/\s]+/\d+`)

// shippedTook matches a cleanup's measured duration: the fake clock it starts on
// and the real one it ends on make it whatever today is.
var shippedTook = regexp.MustCompile(`(exit=\d+) \S+`)

func (r *shippedRun) writef(format string, args ...any) {
	text := shippedTmp.ReplaceAllString(fmt.Sprintf(format, args...), "<tmp>")
	fmt.Fprintf(&r.out, "%s\n", shippedTook.ReplaceAllString(text, "$1 <took>"))
}

func (r *shippedRun) state() (status, at string, aw workflow.Awaiting) {
	r.t.Helper()
	st, err := chain.WorkflowState(flowChainRow(r.t, r.rt))
	if err != nil {
		r.t.Fatalf("chain.WorkflowState: %v", err)
	}
	return string(st.Status), st.At, st.Awaiting
}

// member is the binding whose round the chain awaits.
func (r *shippedRun) member(aw workflow.Awaiting) store.Binding {
	r.t.Helper()
	rows, err := r.rt.Store.ChainMembers("shop")
	if err != nil {
		r.t.Fatalf("ChainMembers: %v", err)
	}
	for _, m := range rows {
		if chain.FlowActorMatch(m.Actor, aw.Member) {
			return chainBinding(r.t, r.rt, m.Binding)
		}
	}
	r.t.Fatalf("no member runs %s", aw.Member)
	return store.Binding{}
}

func (r *shippedRun) answer(step, ifNone string) string {
	left := r.answers[step]
	if len(left) == 0 {
		return ifNone
	}
	r.answers[step] = left[1:]
	return left[0]
}

// close ends what the chain awaits and returns the words the golden names it by.
func (r *shippedRun) close(aw workflow.Awaiting) string {
	r.t.Helper()
	if aw.Member == "" {
		result := r.answer(aw.Step, "green")
		log := "PASS\n"
		word, body, red := strings.Cut(result, " ")
		if red {
			log = body + "\n"
		}
		flowFinishCheck(r.t, r.rt, "shop", word, log)
		return result
	}
	b := r.member(aw)
	if b.Shape != store.ShapeReader {
		result := r.answer(aw.Step, "done")
		body := chainDoneBody()
		if result == "halted" {
			body = chainHaltedBody("step 2 needs a key")
		}
		chainBuilderClose(r.t, r.rt, b.Name, body)
		return result
	}
	var result, body string
	switch {
	case strings.HasSuffix(aw.Step, "review"):
		result = r.answer(aw.Step, "pass")
		body = chainVerdictBody(result)
	case aw.Step == "scan":
		result = r.answer(aw.Step, "0")
		body = chainFindingsBody(len(result) - 1)
	default:
		result = r.answer(aw.Step, "plan")
		body = chainPlanBody()
	}
	if result == "silent" {
		body = chainNoVerdictBody()
	}
	chainReaderClose(r.t, r.rt, b.Name, body)
	return result
}

// show writes the position the chain is in: the prompt it just handed out or
// the command it just started, and how a person sees it.
func (r *shippedRun) show() {
	r.t.Helper()
	status, at, aw := r.state()
	switch {
	case status != string(workflow.StatusRunning):
		r.writef("%s at %s", status, at)
	case aw.Member == "":
		_, row := flowCheckRun(r.t, r.rt, "shop")
		r.writef("runs %s, run %d: %s", aw.Step, row.Run, row.Command)
	default:
		b := r.member(aw)
		prompt, err := r.rt.Store.ReadFile(r.rt.Store.PromptPath(b.Name, b.Round))
		if err != nil {
			r.t.Fatalf("read %s's prompt: %v", b.Name, err)
		}
		r.writef("%s round %d for %s is handed:\n%s", b.Name, b.Round, aw.Step, indentLines(string(prompt)))
	}
	rep, err := Status(context.Background(), r.rt)
	if err != nil {
		r.t.Fatalf("Status: %v", err)
	}
	r.writef("status:\n%sstatus line:\n%s", indentLines(view.RenderStatus(rep)),
		indentLines(view.RenderStatusLine(rep, baseTime, 120)))
	for i, e := range r.deliveries() {
		if i >= r.delivered {
			r.writef("the MasterMind is told:\n%s", indentLines(e.Payload))
			r.delivered++
		}
	}
}

func (r *shippedRun) deliveries() []store.LogEntry {
	var out []store.LogEntry
	for _, e := range chainLog(r.t, r.rt, "shop") {
		if e.Kind == store.KindChain && e.Direction == store.DirToMasterMind {
			out = append(out, e)
		}
	}
	return out
}

func indentLines(text string) string {
	var out strings.Builder
	for line := range strings.Lines(text) {
		out.WriteString("    " + strings.TrimRight(line, " \n") + "\n")
	}
	return out.String()
}

// walk closes round after round until the chain ends.
func (r *shippedRun) walk() {
	r.t.Helper()
	r.show()
	for range 60 {
		status, _, aw := r.state()
		if status != string(workflow.StatusRunning) {
			return
		}
		r.writef("\n== %s ends: %s", aw.Step, r.close(aw))
		r.show()
	}
	r.t.Fatal("the chain never ended")
}

func (r *shippedRun) trace() {
	r.t.Helper()
	doc, err := ChainTrace(context.Background(), r.rt, "shop")
	if err != nil {
		r.t.Fatalf("ChainTrace: %v", err)
	}
	r.writef("\ntrace:\n%s", indentLines(RenderTrace(doc)))
}

func assertChainGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "chains", name+".golden")
	if *updateChainGolden {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatalf("write golden: %v", err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if got == string(want) {
		return
	}
	w, g := strings.Split(string(want), "\n"), strings.Split(got, "\n")
	i := 0
	for i < len(w) && i < len(g) && w[i] == g[i] {
		i++
	}
	t.Fatalf("%s differs at line %d:\nwant %q\ngot  %q", path, i+1,
		strings.Join(w[i:min(i+3, len(w))], "\n"), strings.Join(g[i:min(i+3, len(g))], "\n"))
}

// shippedCases are whole runs of a shipped chain. Together they reach every step
// both chains have, every halt they word, and a resume after each kind of end.
var shippedCases = []struct {
	name    string
	opts    ChainOptions
	plans   int
	answers map[string][]string
	// resumes are applied in turn, one after each end.
	resumes []ResumeOptions
	// visits are the steps the run must pass through, so a case that stops
	// reaching its step fails by name.
	visits []string
}{
	{
		name:  "everything",
		opts:  ChainOptions{Gate: "make check", Regate: ptr(1), Security: ptr(true), Cleanup: "tidy", CleanupAfter: "both"},
		plans: 2,
		answers: map[string][]string{
			"check":      {"red FAIL one", "green"},
			"review":     {"changes", "changes", "pass", "pass"},
			"scan":       {"xx"},
			"fix-check":  {"red FAIL two", "green", "green"},
			"fix-review": {"changes", "pass"},
		},
		visits: []string{
			"build", "check", "repair", "review", "correct", "build-fix", "cleanup-round", "scan",
			"fix-plan", "fix-build", "fix-check", "fix-repair", "fix-review", "fix-correct",
			"fix-rebuild", "fix-cleanup-round", "cleanup-chain",
		},
	},
	{
		name:    "plain",
		opts:    ChainOptions{Security: ptr(false)},
		plans:   1,
		visits:  []string{"build", "review"},
		answers: map[string][]string{},
	},
	{
		name:  "corrections-spent",
		opts:  ChainOptions{Security: ptr(false), MaxCorrections: ptr(1)},
		plans: 1,
		answers: map[string][]string{
			"review": {"changes", "changes", "changes", "changes", "pass"},
		},
		resumes: []ResumeOptions{{MaxCorrections: ptr(2)}},
		visits:  []string{"correct", "build-fix"},
	},
	{
		name:    "no-repairs-left",
		opts:    ChainOptions{Gate: "make check", Security: ptr(false), Regate: ptr(0)},
		plans:   1,
		answers: map[string][]string{"check": {"red FAIL one", "green"}},
		resumes: []ResumeOptions{{From: "check"}},
		visits:  []string{"check", "review"},
	},
	{
		name:    "same-red-twice",
		opts:    ChainOptions{Gate: "make check", Security: ptr(false), Regate: ptr(3)},
		plans:   1,
		answers: map[string][]string{"check": {"red FAIL one", "red FAIL one"}},
		resumes: []ResumeOptions{{From: "build"}},
		visits:  []string{"check", "repair", "review"},
	},
	{
		name:    "halted-builder",
		opts:    ChainOptions{Security: ptr(true)},
		plans:   1,
		answers: map[string][]string{"build": {"halted"}},
		resumes: []ResumeOptions{{}},
		visits:  []string{"build"},
	},
	{
		name:    "reader-without-a-block",
		opts:    ChainOptions{Security: ptr(true)},
		plans:   1,
		answers: map[string][]string{"review": {"silent"}, "scan": {"silent"}},
		resumes: []ResumeOptions{{}, {}},
		visits:  []string{"review", "scan"},
	},
}

// TestShippedChainsReadTheSame pins both shipped chains end to end: the prompts
// the members get, the steps' order, the budgets, the halts and their wording,
// the resumes, the status and the trace.
func TestShippedChainsReadTheSame(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"default", "direct-fix"} {
		for _, tc := range shippedCases {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()

				rt, _ := chainRuntime(t)
				opts := tc.opts
				opts.Workflow = name
				for i := range tc.plans {
					opts.Plans = append(opts.Plans, writePlan(t, fmt.Sprintf("build part %d", i+1)))
				}
				startedChain(t, rt, opts)
				r := &shippedRun{t: t, rt: rt, answers: maps.Clone(tc.answers)}
				r.walk()
				for _, resume := range tc.resumes {
					resume.Name = "shop"
					r.writef("\n== resumed, from=%q", resume.From)
					if _, err := ChainResume(context.Background(), rt, resume); err != nil {
						r.writef("refused: %v", err)
						continue
					}
					r.walk()
				}
				r.trace()
				got := r.out.String()
				want := slices.Clone(tc.visits)
				if name == "direct-fix" && slices.Contains(want, "correct") {
					want = append(want, "fix-direct")
				}
				for _, step := range want {
					if !strings.Contains(got, "== "+step+" ends") {
						t.Errorf("the run never reaches %s", step)
					}
				}
				assertChainGolden(t, name+"-"+tc.name, got)
			})
		}
	}
}

// TestShippedChainsStopAndResume pins the stop: the chain reads stopped, the
// MasterMind is told, and a resume hands the stopped step out again.
func TestShippedChainsStopAndResume(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"default", "direct-fix"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			rt, _ := chainRuntime(t)
			startedChain(t, rt, ChainOptions{Workflow: name, Security: ptr(false)})
			chainBuilderClose(t, rt, "shop", chainDoneBody())
			r := &shippedRun{t: t, rt: rt, answers: map[string][]string{}}
			if _, err := ChainStop(context.Background(), rt, "shop"); err != nil {
				t.Fatalf("ChainStop: %v", err)
			}
			r.show()
			if _, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop", From: "nowhere"}); err != nil {
				r.writef("\n== resumed from nowhere: %v\n", err)
			}
			if _, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop"}); err != nil {
				t.Fatalf("ChainResume: %v", err)
			}
			r.writef("== resumed")
			r.walk()
			r.trace()
			assertChainGolden(t, name+"-stopped", r.out.String())
		})
	}
}

// TestShippedChainsRefuseAndDryRunTheSame pins what a person reads before a
// chain starts: the dry run of both shipped chains, and each refusal an actor,
// a param or a missing plan can draw, from the start and from the dry run's
// problem list.
func TestShippedChainsRefuseAndDryRunTheSame(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"default", "direct-fix"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			rt, _ := chainRuntime(t)
			r := &shippedRun{t: t, rt: rt}
			plan := []string{writePlan(t, "build it")}
			dryRun := func(opts ChainOptions) {
				doc, err := ChainDryRun(context.Background(), rt, opts)
				if err != nil {
					r.writef("  dry run refused: %v", err)
					return
				}
				r.writef("%s", indentLines(RenderChainDryRun(doc)))
			}
			for _, opts := range []ChainOptions{
				{Plans: plan},
				{Plans: plan, Gate: "make check", Security: ptr(true), Cleanup: "tidy", CleanupAfter: "both"},
			} {
				opts.Name, opts.Workflow = "shop", name
				r.writef("dry run:")
				dryRun(opts)
			}
			for i, tc := range []struct {
				label  string
				params map[string]string
				plans  []string
			}{
				{"no plans", nil, nil},
				{"no such builder", map[string]string{"builder": "nobody"}, plan},
				{"no such reviewer", map[string]string{"reviewer": "nobody"}, plan},
				{"an actor name that is no name", map[string]string{"reviewer": "No Body"}, plan},
				{"two actors that do not exist", map[string]string{"reviewer": "nobody", "planner": "noone"}, plan},
				{"a reader as the builder", map[string]string{"builder": "reviewer"}, plan},
				{"a writer as the reviewer", map[string]string{"reviewer": "builder"}, plan},
				{"a scanner as the reviewer", map[string]string{"reviewer": "security"}, plan},
				{"a reviewer as the scanner", map[string]string{"security": "reviewer"}, plan},
				{"a reviewer as the planner", map[string]string{"planner": "reviewer"}, plan},
				{"a researcher everywhere", map[string]string{"reviewer": "researcher", "planner": "researcher", "security": "researcher"}, plan},
				{"no actor at all", map[string]string{"reviewer": ""}, plan},
				{"a param neither chain has", map[string]string{"colour": "red"}, plan},
				{"a count that is no count", map[string]string{"regate": "many"}, plan},
				{"a count below zero", map[string]string{"max_corrections": "-1", "regate": "-1"}, plan},
				{"a switch that is no switch", map[string]string{"scan": "maybe"}, plan},
			} {
				opts := ChainOptions{
					Name: fmt.Sprintf("shop%d", i), Workflow: name, Plans: tc.plans, Params: tc.params,
					Feature: "auth", MasterMindID: testMasterMindName,
				}
				r.writef("\n== %s", tc.label)
				dry, dryErr := ChainDryRun(context.Background(), rt, opts)
				if dryErr != nil {
					r.writef("dry run refused: %v", dryErr)
				}
				for _, p := range dry.Problems {
					r.writef("dry run problem: %s", p)
				}
				if _, err := ChainStart(context.Background(), rt, opts); err == nil {
					r.writef("starts")
				} else {
					r.writef("start refused: %v", err)
				}
			}
			assertChainGolden(t, name+"-before-a-start", r.out.String())
		})
	}
}

// TestAnUnknownWorkflowStartsNothing pins the name lookup in front of a start
// and a dry run: only the two shipped names pass it.
func TestAnUnknownWorkflowStartsNothing(t *testing.T) {
	t.Parallel()

	rt, fg := chainRuntime(t)
	opts := startedChainOptions(t, ChainOptions{Workflow: "custom"})
	const want = `there is no workflow "custom"; the workflows are default and direct-fix`
	if _, err := ChainStart(context.Background(), rt, opts); err == nil || err.Error() != want {
		t.Errorf("ChainStart = %v, want %q", err, want)
	}
	if _, err := ChainDryRun(context.Background(), rt, opts); err == nil || err.Error() != want {
		t.Errorf("ChainDryRun = %v, want %q", err, want)
	}
	assertNothingCreated(t, rt, fg, "shop")
}
