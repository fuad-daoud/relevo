package workflow

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

// The validation rules, one stable exported constant each. The value is the
// word a refusal carries.
const (
	RuleFormat = "format"
	RuleKind   = "rule 2"
	RuleMatch  = "rule 3"
	RuleRef    = "rule 4"
	RuleInputs = "rule 6"
)

// Shape says whether an actor writes the chain's one tree or reads a copy.
type Shape string

const (
	ShapeReader Shape = "reader"
	ShapeWriter Shape = "writer"
)

// ActorInfo is what validation knows about an actor: its shape and the outputs
// it declares.
type ActorInfo struct {
	Shape   Shape
	Outputs Outputs
}

// Given says which chain inputs the caller has.
type Given struct {
	Plans bool
}

// Env is what validation needs from outside the workflow: the actors present,
// the inputs given and the shipped seed names. A nil Given skips rule 6.
type Env struct {
	Actors map[string]ActorInfo
	Given  *Given
	Seeds  []string
}

// Problem is one validation failure: the step it names (empty for a
// workflow-level failure), the rule, and the detail.
type Problem struct {
	Step   string
	Rule   string
	Detail string
}

// String renders a problem as "step <id>: <rule>: <detail>", dropping the step
// prefix for a workflow-level problem.
func (p Problem) String() string {
	if p.Step == "" {
		return p.Rule + ": " + p.Detail
	}
	return "step " + p.Step + ": " + p.Rule + ": " + p.Detail
}

// Validate reports every way a shipped workflow cannot run in env: what the
// params a person chose, the actors they configured and the plans they gave can
// get wrong, and a shipped seed only a newer release has. The graph itself is
// fixed, so no rule here reads it. It never stops at the first failure: it
// returns one Problem per failure, sorted by step then rule.
func Validate(def Definition, env Env) []Problem {
	v := &validator{def: def, env: env}
	for _, id := range slices.Sorted(maps.Keys(def.Steps)) {
		step := def.Steps[id]
		v.checkSeed(id, step.Seed)
		v.checkRun(id, step)
		v.checkReferences(id, step.Seed)
	}
	if env.Given != nil && def.Inputs.Plans == InputRequired && !env.Given.Plans {
		v.add("", RuleInputs, "plans is required but was not given")
	}
	sort.SliceStable(v.problems, func(i, j int) bool {
		a, b := v.problems[i], v.problems[j]
		if a.Step != b.Step {
			return a.Step < b.Step
		}
		if a.Rule != b.Rule {
			return a.Rule < b.Rule
		}
		return a.Detail < b.Detail
	})
	return v.problems
}

// validator carries the definition, the environment, and the problems found so
// far.
type validator struct {
	def      Definition
	env      Env
	problems []Problem
}

func (v *validator) add(step, rule, format string, args ...any) {
	v.problems = append(v.problems, Problem{Step: step, Rule: rule, Detail: fmt.Sprintf(format, args...)})
}

// checkSeed refuses a shipped seed this release does not carry, as a server
// older than the client that posted the workflow has to.
func (v *validator) checkSeed(id, seed string) {
	if name, ok := strings.CutPrefix(seed, "shipped:"); ok && !slices.Contains(v.env.Seeds, name) {
		v.add(id, RuleFormat, "seed shipped:%s is not a shipped seed", name)
	}
}

// checkRun is rules 2 and 3 for a run step: it names a known actor, every match
// is an outcome that actor declares, and every outcome it declares is covered.
func (v *validator) checkRun(id string, step Step) {
	if step.Run == "" {
		return
	}
	name := RenderParams(v.def, step.Run)
	actor, ok := v.env.Actors[name]
	if !ok {
		v.add(id, RuleKind, "run names unknown actor %q", name)
		return
	}
	seen := make(map[string]bool)
	for _, key := range slices.Sorted(maps.Keys(step.On)) {
		v.checkRunMatch(id, key, name, actor.Outputs, seen)
	}
	v.checkRunCoverage(id, step.On, actor.Outputs)
}

// checkReferences is rule 4: a step a seed names exposes the artifact the seed
// reads off it.
func (v *validator) checkReferences(id, seed string) {
	refs, err := Refs(seed)
	if err != nil {
		v.add(id, RuleFormat, "seed: %s", err)
		return
	}
	for _, ref := range refs {
		if ref.Root != "params" && !v.attrFits(ref.Root, ref.Attr) {
			v.add(id, RuleRef, "seed names %s.%s, which %s does not expose", ref.Root, ref.Attr, ref.Root)
		}
	}
}

// attrFits reports whether a step exposes an attribute: a declared artifact, or
// the built-in artifact of its kind and shape.
func (v *validator) attrFits(id, attr string) bool {
	step := v.def.Steps[id]
	switch kindOf(step) {
	case "run":
		actor, ok := v.env.Actors[RenderParams(v.def, step.Run)]
		if !ok {
			return false
		}
		if actor.Outputs[attr].Kind == OutputArtifact {
			return true
		}
		if actor.Shape == ShapeWriter {
			return attr == "report" || attr == "diff"
		}
		return attr == "output"
	case "check", "cleanup":
		return attr == "log"
	case "for-each":
		return attr == "current"
	}
	return false
}
