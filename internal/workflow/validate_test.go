package workflow

import (
	"maps"
	"reflect"
	"testing"
)

// shippedEnv is the actor environment every test validates against: the actors
// the shipped workflows name, with the outputs the shipped agents declare.
func shippedEnv() Env {
	return Env{
		Actors: map[string]ActorInfo{
			"builder":      {Shape: ShapeWriter},
			"reviewer":     {Shape: ShapeReader, Outputs: Outputs{"verdict": {Kind: OutputOneOf, Values: []string{"pass", "changes"}}, "findings": {Kind: OutputArtifact}}},
			"lite-planner": {Shape: ShapeReader, Outputs: Outputs{"plan": {Kind: OutputArtifact}}},
			"planner":      {Shape: ShapeReader, Outputs: Outputs{"plan": {Kind: OutputArtifact}}},
			"security":     {Shape: ShapeReader, Outputs: Outputs{"findings": {Kind: OutputCount}, "report": {Kind: OutputArtifact}}},
		},
		Seeds: []string{"repair", "review", "correct", "scan", "fix", "fix-direct"},
	}
}

func problemTexts(problems []Problem) []string {
	out := []string{}
	for _, p := range problems {
		out = append(out, p.String())
	}
	return out
}

func TestValidateShippedIsClean(t *testing.T) {
	for _, name := range ShippedNames() {
		def, _ := Shipped(name)
		env := shippedEnv()
		env.Given = &Given{Plans: true}
		if problems := Validate(def, env); len(problems) != 0 {
			t.Errorf("%s: %v", name, problems)
		}
	}
}

// TestValidateNamesWhatAPersonGotWrong pins every refusal a shipped workflow
// can still meet, each from one wrong setting, whole and in order.
func TestValidateNamesWhatAPersonGotWrong(t *testing.T) {
	oneOf := func(values ...string) Output { return Output{Kind: OutputOneOf, Values: values} }
	artifact := Output{Kind: OutputArtifact}
	count := Output{Kind: OutputCount}
	for _, tc := range []struct {
		name   string
		params map[string]string
		env    func(*Env)
		want   []string
	}{
		{name: "an actor nobody configured", params: map[string]string{"security": "ghost"}, want: []string{
			`step scan: rule 2: run names unknown actor "ghost"`,
		}},
		{name: "a planner with no plan", params: map[string]string{"planner": "reader"}, env: func(e *Env) {
			e.Actors["reader"] = ActorInfo{Shape: ShapeReader}
		}, want: []string{
			"step build-fix: rule 4: seed names correct.plan, which correct does not expose",
			"step fix-build: rule 4: seed names fix-plan.plan, which fix-plan does not expose",
			"step fix-rebuild: rule 4: seed names fix-correct.plan, which fix-correct does not expose",
		}},
		{name: "a planner whose outcome nothing routes", env: func(e *Env) {
			e.Actors["lite-planner"] = ActorInfo{Shape: ShapeReader, Outputs: Outputs{"plan": artifact, "size": count}}
		}, want: []string{
			"step correct: rule 3: uncovered: size=0",
			"step correct: rule 3: uncovered: size>0",
			"step fix-correct: rule 3: uncovered: size=0",
			"step fix-correct: rule 3: uncovered: size>0",
			"step fix-plan: rule 3: uncovered: size=0",
			"step fix-plan: rule 3: uncovered: size>0",
		}},
		{name: "a verdict with other words", env: func(e *Env) {
			e.Actors["reviewer"] = ActorInfo{Shape: ShapeReader, Outputs: Outputs{"verdict": oneOf("pass", "fail")}}
		}, want: []string{
			`step fix-review: rule 3: match "verdict=changes" is not a declared value of "verdict"`,
			"step fix-review: rule 3: uncovered: verdict=fail",
			`step review: rule 3: match "verdict=changes" is not a declared value of "verdict"`,
			"step review: rule 3: uncovered: verdict=fail",
		}},
		{name: "a verdict that is a count", env: func(e *Env) {
			e.Actors["reviewer"] = ActorInfo{Shape: ShapeReader, Outputs: Outputs{"verdict": count}}
		}, want: []string{
			`step fix-review: rule 3: count match "verdict=changes" is only =0 or >0`,
			`step fix-review: rule 3: count match "verdict=pass" is only =0 or >0`,
			"step fix-review: rule 3: uncovered: verdict=0",
			"step fix-review: rule 3: uncovered: verdict>0",
			`step review: rule 3: count match "verdict=changes" is only =0 or >0`,
			`step review: rule 3: count match "verdict=pass" is only =0 or >0`,
			"step review: rule 3: uncovered: verdict=0",
			"step review: rule 3: uncovered: verdict>0",
		}},
		{name: "findings that are no count", env: func(e *Env) {
			e.Actors["security"] = ActorInfo{Shape: ShapeReader, Outputs: Outputs{"findings": artifact}}
		}, want: []string{
			`step scan: rule 3: match "findings=0" branches on artifact "findings"`,
			`step scan: rule 3: match "findings>0" names "findings", which is not a count`,
			"step scan: rule 3: uncovered: done",
		}},
		{name: "a seed only a newer release ships", env: func(e *Env) {
			e.Seeds = []string{"repair", "review", "correct", "fix"}
		}, want: []string{"step scan: format: seed shipped:scan is not a shipped seed"}},
		{name: "no plan", env: func(e *Env) { e.Given = &Given{} }, want: []string{
			"rule 6: plans is required but was not given",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def, err := WithParams(Default(), tc.params)
			if err != nil {
				t.Fatalf("WithParams: %v", err)
			}
			env := shippedEnv()
			if tc.env != nil {
				tc.env(&env)
			}
			if got := problemTexts(Validate(def, env)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("problems = %q\nwant %q", got, tc.want)
			}
		})
	}
}

// TestValidateReadsEveryBuiltInArtifact pins rule 4's built-in artifacts by
// step kind and actor shape, and a reference that does not parse.
func TestValidateReadsEveryBuiltInArtifact(t *testing.T) {
	seeded := func(seed string) Definition {
		def := Default()
		def.Steps = maps.Clone(def.Steps)
		step := def.Steps["build"]
		step.Seed = seed
		def.Steps["build"] = step
		return def
	}
	for seed, want := range map[string][]string{
		"{{plans.current}} {{build-fix.report}} {{build-fix.diff}} {{review.output}} {{check.log}} {{cleanup-round.log}} {{params.gate}}": {},
		"{{plans.all}}":        {"step build: rule 4: seed names plans.all, which plans does not expose"},
		"{{build-fix.output}}": {"step build: rule 4: seed names build-fix.output, which build-fix does not expose"},
		"{{review.diff}}":      {"step build: rule 4: seed names review.diff, which review does not expose"},
		"{{ghost.plan}}":       {"step build: rule 4: seed names ghost.plan, which ghost does not expose"},
		"{{scan-gate.x}}":      {"step build: rule 4: seed names scan-gate.x, which scan-gate does not expose"},
		"{{plans.current":      {`step build: format: seed: workflow: unterminated reference at "{{plans.current"`},
	} {
		if got := problemTexts(Validate(seeded(seed), shippedEnv())); !reflect.DeepEqual(got, want) {
			t.Errorf("seed %q: problems = %q, want %q", seed, got, want)
		}
	}
}

func TestProblemStringNamesTheStep(t *testing.T) {
	for want, p := range map[string]Problem{
		"step build: rule 2: bad": {Step: "build", Rule: RuleKind, Detail: "bad"},
		"rule 6: bad":             {Rule: RuleInputs, Detail: "bad"},
	} {
		if got := p.String(); got != want {
			t.Errorf("String = %q, want %q", got, want)
		}
	}
}
