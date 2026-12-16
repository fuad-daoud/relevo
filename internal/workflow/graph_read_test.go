package workflow

import (
	"slices"
	"testing"
)

// graphSample is a workflow whose steps cover every kind the graph readers
// report: a run, a check, a cleanup, a for-each, a budget with a then, and a
// step that names no actor at all.
const graphSample = `{
  "name": "sample",
  "start": "each-plan",
  "steps": {
    "sweep": {"cleanup": "make clean", "on": {"done": "build"}},
    "build": {"run": "builder", "budget": {"max": 2, "per": "chain", "then": "repair"}, "on": {"done": "check"}},
    "check": {"check": "{{params.gate}}", "on": {"green": "done", "red": "repair"}},
    "repair": {"run": "builder", "on": {"done": "done"}},
    "each-plan": {"for-each": "plans", "on": {"next": "build", "empty": "done"}},
    "gate": {"when": "{{params.scan}}", "on": {"true": "done", "false": "done"}}
  }
}
`

func TestStepKindNamesASingleKind(t *testing.T) {
	def := mustParse(t, graphSample)
	for id, want := range map[string]string{
		"sweep":     "cleanup",
		"build":     "run",
		"check":     "check",
		"each-plan": "for-each",
		"gate":      "when",
	} {
		if got := kindOf(def.Steps[id]); got != want {
			t.Errorf("kindOf(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestStepKindIsEmptyWithoutOneKind(t *testing.T) {
	// A step with two kinds is not read as either, so it has no single kind to
	// report.
	def := mustParse(t, `{
  "name": "sample",
  "start": "twin",
  "steps": {
    "twin": {"run": "builder", "when": "true", "on": {"done": "done"}}
  }
}
`)
	if got := kindOf(def.Steps["twin"]); got != "" {
		t.Errorf("kindOf(twin) = %q, want empty for a step with two kinds", got)
	}
}

func TestStepEdgesAreTheOnTargetsAndTheBudgetThen(t *testing.T) {
	def := mustParse(t, graphSample)
	edges := stepEdges(def)

	for id, want := range map[string][]string{
		"sweep": {"build"},
		// build carries both an on target and a budget then, so it has two edges.
		"build":     {"check", "repair"},
		"check":     {"repair"},
		"each-plan": {"build"},
	} {
		if !slices.Equal(edges[id], want) {
			t.Errorf("stepEdges(%q) = %v, want %v", id, edges[id], want)
		}
	}
	// done and halt are sinks: neither names a step, so neither is an edge.
	for _, id := range []string{"repair", "gate"} {
		if len(edges[id]) != 0 {
			t.Errorf("stepEdges(%q) = %v, want no edge to a sink", id, edges[id])
		}
	}
}
