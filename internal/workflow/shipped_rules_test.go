package workflow

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
)

// shippedVariants are the graphs a chain can run: each shipped workflow whole,
// with its cleanup steps dropped, and with only one of the two kept.
func shippedVariants(t *testing.T) map[string]Definition {
	t.Helper()
	out := map[string]Definition{}
	for _, name := range ShippedNames() {
		def, ok := Shipped(name)
		if !ok {
			t.Fatalf("no shipped workflow %q", name)
		}
		out[name] = def
		for label, params := range map[string]map[string]string{
			"pruned":       nil,
			"round clean":  {"cleanup_round": "make clean"},
			"chain clean":  {"cleanup_chain": "make clean"},
			"cleaned both": {"cleanup_round": "make clean", "cleanup_chain": "make clean"},
		} {
			with, err := WithParams(def, params)
			if err != nil {
				t.Fatalf("WithParams: %v", err)
			}
			out[name+", "+label] = PruneEmptyCleanup(with)
		}
	}
	return out
}

// graphProblems lists every way a graph breaks what the engine takes for
// granted: nothing checks these when a chain starts, because the graph is fixed.
func graphProblems(def Definition) []string {
	g := graphCheck{def: def, edges: stepEdges(def)}
	if err := ValidName(def.Name); err != nil {
		g.add("", "its name is not valid")
	}
	if _, ok := def.Steps[def.Start]; !ok {
		g.add("", "start %q is not a step", def.Start)
		return g.found
	}
	reach := reachableFrom(g.edges, def.Start)
	for _, id := range slices.Sorted(maps.Keys(def.Steps)) {
		if err := ValidName(id); err != nil || slices.Contains([]string{"done", "params", "else"}, id) {
			g.add(id, "its id is not valid")
		}
		if !reach[id] {
			g.add(id, "nothing reaches it")
		}
		g.checkKind(id, def.Steps[id])
		g.checkTargets(id, def.Steps[id])
		g.checkTexts(id, def.Steps[id])
		g.checkBudget(id, def.Steps[id].Budget)
	}
	g.checkLoops()
	sort.Strings(g.found)
	return g.found
}

type graphCheck struct {
	def   Definition
	edges map[string][]string
	found []string
}

func (g *graphCheck) add(id, format string, args ...any) {
	g.found = append(g.found, strings.TrimSpace(id+" "+fmt.Sprintf(format, args...)))
}

// checkKind: one kind, with exactly the edges a kind of fixed outcomes has.
func (g *graphCheck) checkKind(id string, step Step) {
	want, fixed := map[string][]string{
		"check":    {"green", "red"},
		"cleanup":  {"done"},
		"for-each": {"empty", "next"},
		"when":     {"false", "true"},
	}[kindOf(step)]
	switch {
	case kindOf(step) == "":
		g.add(id, "it has %d kinds", len(step.Kinds()))
	case fixed && !slices.Equal(slices.Sorted(maps.Keys(step.On)), want):
		g.add(id, "its edges are not %v", want)
	}
	if step.ForEach != "" && step.ForEach != "plans" {
		g.add(id, "it walks something other than the plans")
	}
	if step.When != "" {
		refs, _ := Refs(step.When)
		if !IsSingleRef(step.When) || refs[0].Root != "params" || g.def.Params[refs[0].Attr].Kind != ParamBool {
			g.add(id, "its when is not one bool param")
		}
	}
}

func (g *graphCheck) checkTargets(id string, step Step) {
	for _, to := range g.edges[id] {
		if _, ok := g.def.Steps[to]; !ok {
			g.add(id, "it goes to %q, which is not a step", to)
		}
	}
}

// checkTexts: every reference reads a param, except a seed's, which may read a
// step that every path to this one has been through.
func (g *graphCheck) checkTexts(id string, step Step) {
	texts := map[string]string{"run": step.Run, "check": step.Check, "cleanup": step.Cleanup, "seed": step.Seed}
	for key, to := range step.On {
		texts["on "+key] = to.Reason
	}
	if step.Budget != nil {
		texts["budget then"] = step.Budget.Then.Reason
	}
	for field, text := range texts {
		refs, err := Refs(text)
		if err != nil {
			g.add(id, "its %s does not parse", field)
		}
		for _, ref := range refs {
			switch {
			case ref.Root == "params":
				if _, ok := g.def.Params[ref.Attr]; !ok {
					g.add(id, "its %s reads %q, which is not a param", field, ref.Attr)
				}
			case field != "seed":
				g.add(id, "its %s reads a step", field)
			case ref.Root == id || g.reachesWithout(ref.Root, id):
				g.add(id, "its seed reads %s, which may not have run", ref.Root)
			}
		}
	}
}

// reachesWithout reports whether some path from the start gets to id without
// passing through step.
func (g *graphCheck) reachesWithout(step, id string) bool {
	edges := maps.Clone(g.edges)
	delete(edges, step)
	return step != g.def.Start && reachableFrom(edges, g.def.Start)[id]
}

func (g *graphCheck) checkBudget(id string, b *Budget) {
	if b == nil {
		return
	}
	if refs, _ := Refs(b.Max.Ref); b.Max.Ref != "" && (!IsSingleRef(b.Max.Ref) || g.def.Params[refs[0].Attr].Kind != ParamInt) {
		g.add(id, "its budget is not an int param")
	}
	for _, per := range b.Per.Steps {
		if _, ok := g.def.Steps[per]; !ok {
			g.add(id, "its budget resets at %q, which is not a step", per)
		}
	}
}

// checkLoops: every cycle passes a for-each, which the plans bound, or a budget
// whose count does not reset inside that same cycle.
func (g *graphCheck) checkLoops() {
	bounded := func(id string) bool {
		step := g.def.Steps[id]
		return step.ForEach != "" || step.Budget != nil
	}
	// loops holds the edges left once every bounded step but keep is gone.
	loops := func(keep string) map[string][]string {
		edges := map[string][]string{}
		for id, to := range g.edges {
			if !bounded(id) || id == keep {
				edges[id] = to
			}
		}
		return edges
	}
	cycles := func(edges map[string][]string, a, b string) bool {
		for _, next := range edges[a] {
			if reachableFrom(edges, next)[b] && reachableFrom(edges, b)[a] {
				return true
			}
		}
		return false
	}
	for id, step := range g.def.Steps {
		if !bounded(id) && cycles(loops(""), id, id) {
			g.add(id, "it is on a loop nothing bounds")
		}
		if step.Budget == nil {
			continue
		}
		for _, per := range step.Budget.Per.Steps {
			if cycles(loops(id), id, per) {
				g.add(id, "its budget resets at %s, inside its own loop", per)
			}
		}
	}
}

// TestShippedGraphsAreSound pins what nothing checks when a chain starts.
func TestShippedGraphsAreSound(t *testing.T) {
	for name, def := range shippedVariants(t) {
		if problems := graphProblems(def); len(problems) != 0 {
			t.Errorf("%s: %v", name, problems)
		}
		for id, step := range def.Steps {
			if name, ok := strings.CutPrefix(step.Seed, "shipped:"); ok && !slices.Contains(ShippedSeeds(), name) {
				t.Errorf("%s: step %s has no seed %q", def.Name, id, name)
			}
		}
	}
}

// TestGraphProblemsFindsEachDefect pins the check above: one wrong edit of the
// shipped default per rule, and the problem it has to report.
func TestGraphProblemsFindsEachDefect(t *testing.T) {
	for _, tc := range []struct {
		step string
		edit func(*Definition, *Step)
		want []string
	}{
		{"build", func(_ *Definition, s *Step) { s.Check = "true" }, []string{"build it has 2 kinds"}},
		{"check", func(_ *Definition, s *Step) { delete(s.On, "red") }, []string{"check its edges are not [green red]", "repair nothing reaches it"}},
		{"plans", func(_ *Definition, s *Step) { s.ForEach = "{{correct.plan}}" }, []string{"plans it walks something other than the plans"}},
		{"scan-gate", func(_ *Definition, s *Step) { s.When = "{{params.gate}}" }, []string{"scan-gate its when is not one bool param"}},
		{"build", func(_ *Definition, s *Step) { s.On["done"] = StepTarget("ghost") }, []string{`build it goes to "ghost", which is not a step`}},
		{"build", func(_ *Definition, s *Step) { s.Run = "{{params.ghost}}" }, []string{`build its run reads "ghost", which is not a param`}},
		{"check", func(_ *Definition, s *Step) { s.Check = "{{build.report}}" }, []string{"check its check reads a step"}},
		{"build", func(_ *Definition, s *Step) { s.Seed = "{{correct.plan}}" }, []string{"build its seed reads correct, which may not have run"}},
		{"build", func(_ *Definition, s *Step) { s.Seed = "{{correct.plan" }, []string{"build its seed does not parse"}},
		{"repair", func(_ *Definition, s *Step) { s.Budget.Max = Limit{Ref: "{{params.gate}}"} }, []string{"repair its budget is not an int param"}},
		{"repair", func(_ *Definition, s *Step) { s.Budget.Per.Steps = []string{"ghost"} }, []string{`repair its budget resets at "ghost", which is not a step`}},
		{"repair", func(_ *Definition, s *Step) { s.Budget.Per.Steps = []string{"check"} }, []string{"repair its budget resets at check, inside its own loop"}},
		{"repair", func(_ *Definition, s *Step) { s.Budget = nil }, []string{
			"check it is on a loop nothing bounds", "cleanup-round it is on a loop nothing bounds", "repair it is on a loop nothing bounds",
		}},
		{"build", func(d *Definition, _ *Step) { d.Start = "ghost" }, []string{`start "ghost" is not a step`}},
		{"build", func(d *Definition, _ *Step) { d.Name = "No Name" }, []string{"its name is not valid"}},
		{"build", func(d *Definition, s *Step) { d.Steps["else"] = *s }, []string{"else its id is not valid", "else nothing reaches it"}},
	} {
		def := Default()
		step := def.Steps[tc.step]
		tc.edit(&def, &step)
		def.Steps[tc.step] = step
		got := graphProblems(def)
		for _, want := range tc.want {
			if !slices.Contains(got, want) {
				t.Errorf("%s: problems = %q, want %q", tc.step, got, want)
			}
		}
	}
	if !reflect.DeepEqual(graphProblems(Default()), []string(nil)) {
		t.Error("an edit leaked into the shipped default")
	}
}
