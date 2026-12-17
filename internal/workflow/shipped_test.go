package workflow

import (
	"encoding/json"
	"maps"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestDefaultIsTheSpecDefault(t *testing.T) {
	def := Default()
	if def.Name != "default" || def.Start != "plans" {
		t.Fatalf("name, start = %q, %q", def.Name, def.Start)
	}
	if want := (Inputs{Plans: InputRequired}); def.Inputs != want {
		t.Fatalf("inputs = %+v, want %+v", def.Inputs, want)
	}
	wantParams := map[string]Param{
		"builder":         {Kind: ParamString, Str: "builder"},
		"reviewer":        {Kind: ParamString, Str: "reviewer"},
		"planner":         {Kind: ParamString, Str: "lite-planner"},
		"security":        {Kind: ParamString, Str: "security"},
		"scan":            {Kind: ParamBool, Bool: true},
		"gate":            {Kind: ParamString, Str: ""},
		"cleanup_round":   {Kind: ParamString, Str: ""},
		"cleanup_chain":   {Kind: ParamString, Str: ""},
		"regate":          {Kind: ParamInt, Int: 1},
		"max_corrections": {Kind: ParamInt, Int: 3},
	}
	if !reflect.DeepEqual(def.Params, wantParams) {
		t.Fatalf("params = %+v, want %+v", def.Params, wantParams)
	}
	wantSteps := []string{
		"plans", "build", "check", "repair", "review", "correct", "build-fix",
		"cleanup-round", "scan-gate", "scan", "fix-plan", "fix-build", "fix-check", "fix-repair",
		"fix-review", "fix-correct", "fix-rebuild", "fix-cleanup-round", "cleanup-chain",
	}
	for _, name := range wantSteps {
		if _, ok := def.Steps[name]; !ok {
			t.Fatalf("missing step %q", name)
		}
	}
	if len(def.Steps) != len(wantSteps) {
		t.Fatalf("steps = %d, want %d", len(def.Steps), len(wantSteps))
	}
}

func TestShippedSeeds(t *testing.T) {
	want := []string{"repair", "review", "correct", "scan", "fix", "fix-direct"}
	if got := ShippedSeeds(); !reflect.DeepEqual(got, want) {
		t.Fatalf("ShippedSeeds = %v, want %v", got, want)
	}
}

func TestShippedReturnsTheNamedWorkflow(t *testing.T) {
	t.Parallel()

	def, ok := Shipped("default")
	if !ok || def.Name != "default" {
		t.Fatalf("Shipped(default) = %+v, %v, want the default definition", def, ok)
	}
	direct, ok := Shipped("direct-fix")
	if !ok || direct.Name != "direct-fix" {
		t.Fatalf("Shipped(direct-fix) = %+v, %v, want the direct-fix definition", direct, ok)
	}
	if _, ok := Shipped("bogus"); ok {
		t.Fatal("Shipped(bogus): want false for an unknown shipped name")
	}
}

func TestIsShippedNamesTheShippedWorkflows(t *testing.T) {
	t.Parallel()

	if !IsShipped(Default()) {
		t.Error("IsShipped(default): want true")
	}
	direct, ok := Shipped("direct-fix")
	if !ok {
		t.Fatal("Shipped(direct-fix): want true")
	}
	if !IsShipped(direct) {
		t.Error("IsShipped(direct-fix): want true")
	}
	if IsShipped(Definition{Name: "custom"}) {
		t.Error("IsShipped(custom): want false")
	}
}

// TestShippedSeedsAllEmbedded pins ShippedSeeds to the templates the binary
// embeds: every name it lists has its own file, and no embedded file is left
// out.
func TestShippedSeedsAllEmbedded(t *testing.T) {
	entries, err := seedFS.ReadDir("seeds")
	if err != nil {
		t.Fatalf("read embedded seeds: %v", err)
	}
	var embedded []string
	for _, e := range entries {
		embedded = append(embedded, strings.TrimSuffix(e.Name(), ".md"))
	}
	got := append([]string(nil), ShippedSeeds()...)
	sort.Strings(got)
	sort.Strings(embedded)
	if !reflect.DeepEqual(got, embedded) {
		t.Fatalf("ShippedSeeds = %v, embedded = %v", got, embedded)
	}
}

func TestDefaultCheckRoutesGreenToReviewAndRedToRepair(t *testing.T) {
	def := Default()
	if got, want := def.Steps["check"].On, map[string]Target{
		"green": StepTarget("review"),
		"red":   StepTarget("repair"),
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("check on = %+v, want %+v", got, want)
	}
	if got, want := def.Steps["fix-check"].On, map[string]Target{
		"green": StepTarget("fix-review"),
		"red":   StepTarget("fix-repair"),
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("fix-check on = %+v, want %+v", got, want)
	}
}

// TestDefaultCleanupPlacement pins where the cleanup steps sit: builder closes
// flow through the round cleanup before the check, fix closes through the fix
// round cleanup before the fix check, and every edge that finished the chain
// flows through the chain cleanup first. Pointing build's done edge straight
// at check is the mutation this test catches.
func TestDefaultCleanupPlacement(t *testing.T) {
	assertCleanupPlacement(t, Default(), "build", "repair", "build-fix")
}

// TestDirectFixCleanupPlacement holds the direct-fix workflow to the default's
// placement, with its one extra writer step, so a cleanup configured for a repo
// runs whichever shipped workflow the chain picks.
func TestDirectFixCleanupPlacement(t *testing.T) {
	def, ok := Shipped("direct-fix")
	if !ok {
		t.Fatal("Shipped(direct-fix): want true")
	}
	assertCleanupPlacement(t, def, "build", "repair", "build-fix", "fix-direct")
}

func assertCleanupPlacement(t *testing.T, def Definition, writers ...string) {
	t.Helper()
	for _, param := range []string{"cleanup_round", "cleanup_chain"} {
		p, ok := def.Params[param]
		if !ok || p != (Param{Kind: ParamString}) {
			t.Errorf("param %s = %+v, want an empty string param", param, p)
		}
	}
	edge := func(step, match string) Target {
		t.Helper()
		on, ok := def.Steps[step].On[match]
		if !ok {
			t.Fatalf("step %s has no %s edge", step, match)
		}
		return on
	}
	for _, step := range writers {
		if got := edge(step, "done"); got != StepTarget("cleanup-round") {
			t.Errorf("%s done = %+v, want the round cleanup", step, got)
		}
	}
	if got := edge("cleanup-round", "done"); got != StepTarget("check") {
		t.Errorf("cleanup-round done = %+v, want check", got)
	}
	for _, step := range []string{"fix-build", "fix-rebuild", "fix-repair"} {
		if got := edge(step, "done"); got != StepTarget("fix-cleanup-round") {
			t.Errorf("%s done = %+v, want the fix round cleanup", step, got)
		}
	}
	if got := edge("fix-cleanup-round", "done"); got != StepTarget("fix-check") {
		t.Errorf("fix-cleanup-round done = %+v, want fix-check", got)
	}
	for _, tc := range [][2]string{{"scan-gate", "false"}, {"scan", "findings=0"}, {"fix-review", "verdict=pass"}} {
		if got := edge(tc[0], tc[1]); got != StepTarget("cleanup-chain") {
			t.Errorf("%s %s = %+v, want the chain cleanup", tc[0], tc[1], got)
		}
	}
	if got := edge("cleanup-chain", "done"); got != DoneTarget() {
		t.Errorf("cleanup-chain done = %+v, want done", got)
	}
	for id, step := range def.Steps {
		for match, target := range step.On {
			switch {
			case target == StepTarget("check") && id != "cleanup-round":
				t.Errorf("%s %s targets check past the round cleanup", id, match)
			case target == StepTarget("fix-check") && id != "fix-cleanup-round":
				t.Errorf("%s %s targets fix-check past the fix round cleanup", id, match)
			case target == DoneTarget() && id != "cleanup-chain":
				t.Errorf("%s %s finishes past the chain cleanup", id, match)
			}
		}
	}
	if problems := Validate(def, shippedEnv()); len(problems) != 0 {
		t.Errorf("%s validates with %v, want clean", def.Name, problems)
	}
}

func TestDirectFixRoutesChangesThroughFixDirect(t *testing.T) {
	t.Parallel()

	def, ok := Shipped("direct-fix")
	if !ok {
		t.Fatal("Shipped(direct-fix): want true")
	}
	if got, want := def.Steps["review"].On, map[string]Target{
		"verdict=pass":    StepTarget("plans"),
		"verdict=changes": StepTarget("fix-direct"),
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("review on = %+v, want %+v", got, want)
	}
	if got, want := def.Steps["fix-direct"].On, map[string]Target{
		"done": StepTarget("cleanup-round"),
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("fix-direct on = %+v, want %+v", got, want)
	}
	budget := def.Steps["fix-direct"].Budget
	if budget == nil || budget.Max.Count != 1 || !reflect.DeepEqual(budget.Per.Steps, []string{"plans"}) ||
		budget.Then != StepTarget("correct") {
		t.Fatalf("fix-direct budget = %+v, want max 1 per plans then correct", budget)
	}
}

func TestDirectFixOverflowsToCorrectAfterOneVisit(t *testing.T) {
	t.Parallel()

	def, ok := Shipped("direct-fix")
	if !ok {
		t.Fatal("Shipped(direct-fix): want true")
	}
	def.Params["gate"] = Param{Kind: ParamString, Str: "make check"}
	s, actions := Start(def, StartInputs{Plans: []string{"plan-1.md"}})
	if a := only(t, actions); a.Kind != ActionSend || a.Step != "build" {
		t.Fatalf("start action = %+v, want a send to build", a)
	}
	s = advance(t, def, s, Event{Kind: EventStepClosed, Step: "build", Member: "builder", Status: "done"}, ActionRunCheck, "check")
	s = checkRun(t, def, s, "check", 1, "green", "review")
	s = stepClose(t, def, s, "review", "reviewer", map[string]string{"verdict": "changes"}, "fix-direct")
	s = advance(t, def, s, Event{Kind: EventStepClosed, Step: "fix-direct", Member: "builder", Status: "done"}, ActionRunCheck, "check")
	s = checkRun(t, def, s, "check", 2, "green", "review")
	stepClose(t, def, s, "review", "reviewer", map[string]string{"verdict": "changes"}, "correct")
}

func TestDefaultWithNoGateGoesFromBuildToReview(t *testing.T) {
	t.Parallel()

	def := Default()
	s, actions := Start(def, StartInputs{Plans: []string{"plan-1.md"}})
	if len(actions) != 1 || actions[0].Step != "build" {
		t.Fatalf("start actions = %+v, want one send to build", actions)
	}
	_, actions = Next(def, s, Event{Kind: EventStepClosed, Step: "build", Member: "builder", Status: "done"})
	if len(actions) != 1 || actions[0].Kind != ActionSend || actions[0].Step != "review" {
		t.Fatalf("build close actions = %+v, want a send to review with no check run", actions)
	}
}

// Every form a relevo posts its workflow in is as shipped: any value of a param, and
// the empty cleanup steps left in or cut.
func TestIsAsShippedTakesWhatAClientPosts(t *testing.T) {
	t.Parallel()
	for _, name := range ShippedNames() {
		for _, cleanup := range []map[string]string{{}, {"cleanup_round": "make clean"}, {"cleanup_chain": "make clean"}, {"cleanup_round": "a", "cleanup_chain": "b"}} {
			for _, scan := range []string{"true", "false"} {
				values := map[string]string{"scan": scan, "max_corrections": "20", "regate": "0", "gate": "make check", "reviewer": "mine"}
				maps.Copy(values, cleanup)
				shipped, _ := Shipped(name)
				def, err := WithParams(shipped, values)
				if err != nil {
					t.Fatal(err)
				}
				def.Description = "said otherwise"
				for form, posted := range map[string]Definition{"whole": def, "cut": PruneEmptyCleanup(def)} {
					raw, err := json.Marshal(posted)
					if err != nil {
						t.Fatal(err)
					}
					read, err := Parse(raw)
					if err != nil {
						t.Fatal(err)
					}
					if !IsAsShipped(read) {
						t.Errorf("%s, %s, scan %s, cleanup %v: not as shipped", name, form, scan, cleanup)
					}
				}
			}
		}
	}
}

func TestIsAsShippedRefusesAnyOtherDefinition(t *testing.T) {
	t.Parallel()
	step := func(id string, change func(*Step)) func(*Definition) {
		return func(def *Definition) {
			s := def.Steps[id]
			change(&s)
			def.Steps[id] = s
		}
	}
	for name, change := range map[string]func(*Definition){
		"another name":                  func(def *Definition) { def.Name = "custom" },
		"the other's name":              func(def *Definition) { def.Name = "direct-fix" },
		"a budget in a step":            step("correct", func(s *Step) { s.Budget.Max = Limit{Count: 1000000} }),
		"a budget in a step as text":    step("correct", func(s *Step) { s.Budget.Max = Limit{Ref: "1000000"} }),
		"no budget":                     step("correct", func(s *Step) { s.Budget = nil }),
		"a budget that never ends":      step("correct", func(s *Step) { s.Budget.Per = Per{Steps: []string{"review"}} }),
		"a budget that does not encode": step("correct", func(s *Step) { s.Budget.Per = Per{} }),
		"an edge elsewhere":             step("review", func(s *Step) { s.On["verdict=changes"] = StepTarget("build") }),
		"a command in a step":           step("check", func(s *Step) { s.Check = "make all" }),
		"a step more":                   func(def *Definition) { def.Steps["again"] = def.Steps["build"] },
		"a param more":                  func(def *Definition) { def.Params["more"] = Param{Kind: ParamInt, Int: 1} },
		"a param less":                  func(def *Definition) { delete(def.Params, "regate") },
		"a param of another kind":       func(def *Definition) { def.Params["regate"] = Param{Kind: ParamString, Str: "1"} },
		"another start":                 func(def *Definition) { def.Start = "scan-gate" },
	} {
		def := Default()
		change(&def)
		if IsAsShipped(def) {
			t.Errorf("%s: as shipped, want it refused", name)
		}
	}
}
