package workflow

import "fmt"

// RefTarget is a resolved reference: the value it names. Inline carries text
// rendered as it is, and Key a path a caller can open. One of the two carries
// the value.
type RefTarget struct {
	Inline string
	Key    string
}

// ResolveRef resolves one reference against a run's definition and state: a
// param, a for-each step's current item, or a step's latest artifact.
func ResolveRef(def Definition, s State, ref Ref) (RefTarget, error) {
	if ref.Root == "params" {
		p, ok := def.Params[ref.Attr]
		if !ok {
			return RefTarget{}, fmt.Errorf("workflow: unknown param %q", ref.Attr)
		}
		return RefTarget{Inline: p.render()}, nil
	}
	if _, ok := def.Steps[ref.Root]; !ok {
		return RefTarget{}, fmt.Errorf("workflow: unknown step %q", ref.Root)
	}
	if ref.Attr == "current" {
		it, ok := s.Iter[ref.Root]
		if !ok || it.Index < 0 || it.Index >= len(it.Items) {
			return RefTarget{}, fmt.Errorf("workflow: %s has no current item", ref.Root)
		}
		return RefTarget{Key: it.Items[it.Index]}, nil
	}

	r, ok := s.Results[ref.Root]
	if !ok {
		return RefTarget{}, fmt.Errorf("workflow: %s has not run", ref.Root)
	}
	keys := r.Artifacts[ref.Attr]
	if len(keys) == 0 {
		return RefTarget{}, fmt.Errorf("workflow: %s exposes no artifact %q", ref.Root, ref.Attr)
	}
	return RefTarget{Key: keys[0]}, nil
}
