package workflow

import (
	"maps"
	"slices"
	"sort"
)

// stepEdges returns each step's step-targets: its on targets and its budget
// then. done and halt targets are sinks and carry no edge.
func stepEdges(def Definition) map[string][]string {
	edges := make(map[string][]string, len(def.Steps))
	for id := range def.Steps {
		step := def.Steps[id]
		for _, key := range slices.Sorted(maps.Keys(step.On)) {
			if t := step.On[key]; t.Kind == TargetStep {
				edges[id] = append(edges[id], t.Step)
			}
		}
		if step.Budget != nil && step.Budget.Then.Kind == TargetStep {
			edges[id] = append(edges[id], step.Budget.Then.Step)
		}
		sort.Strings(edges[id])
	}
	return edges
}

// kindOf returns a step's single kind, or empty when it does not have exactly
// one: a stored step of a kind this release dropped carries none.
func kindOf(s Step) string {
	kinds := s.Kinds()
	if len(kinds) != 1 {
		return ""
	}
	return kinds[0]
}

func reachableFrom(edges map[string][]string, start string) map[string]bool {
	seen := map[string]bool{start: true}
	queue := []string{start}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		for _, m := range edges[n] {
			if !seen[m] {
				seen[m] = true
				queue = append(queue, m)
			}
		}
	}
	return seen
}
