package workflow

import (
	"slices"
	"strings"
)

// checkRunMatch is rule 3 for one match: it names an outcome the actor declares,
// in the form that outcome's kind takes. done names none.
func (v *validator) checkRunMatch(id, key, actorName string, declared Outputs, seen map[string]bool) {
	if name, ok := strings.CutSuffix(key, ">0"); ok {
		if out, ok := declared[name]; !ok {
			v.addOutcomeHint(id, actorName, name, "", true, seen)
		} else if out.Kind != OutputCount {
			v.add(id, RuleMatch, "match %q names %q, which is not a count", key, name)
		}
		return
	}
	if name, value, ok := strings.Cut(key, "="); ok {
		v.checkOutcomeMatch(id, key, name, value, actorName, declared, seen)
	}
}

func (v *validator) checkOutcomeMatch(id, key, name, value, actorName string, declared Outputs, seen map[string]bool) {
	out, ok := declared[name]
	switch {
	case !ok:
		v.addOutcomeHint(id, actorName, name, value, false, seen)
	case out.Kind == OutputArtifact:
		v.add(id, RuleMatch, "match %q branches on artifact %q", key, name)
	case out.Kind == OutputOneOf && !slices.Contains(out.Values, value):
		v.add(id, RuleMatch, "match %q is not a declared value of %q", key, name)
	case out.Kind == OutputCount && value != "0":
		v.add(id, RuleMatch, "count match %q is only =0 or >0", key)
	}
}

func (v *validator) addOutcomeHint(id, actorName, name, value string, count bool, seen map[string]bool) {
	if seen[name] {
		return
	}
	seen[name] = true
	if suggested, ok := SuggestOutputs(name, value, count); ok {
		data, err := suggested.MarshalJSON()
		if err == nil {
			v.add(id, RuleMatch, "actor %q declares no outcome %q; declare it with: relevo config set actors.%s.outputs '%s'", actorName, name, actorName, string(data))
			return
		}
	}
	v.add(id, RuleMatch, "actor %q declares no outcome %q; declare it in actors.%s.outputs", actorName, name, actorName)
}

// checkRunCoverage requires every declared outcome to be covered. A run with no
// outcomes covers done.
func (v *validator) checkRunCoverage(id string, on map[string]Target, declared Outputs) {
	if len(declared.Outcomes()) == 0 {
		if _, done := on["done"]; !done {
			v.add(id, RuleMatch, "uncovered: done")
		}
		return
	}
	for _, name := range declared.Outcomes() {
		v.checkOutcomeCoverage(id, name, declared[name], on)
	}
}

func (v *validator) checkOutcomeCoverage(id, name string, out Output, on map[string]Target) {
	switch out.Kind {
	case OutputOneOf:
		for _, value := range out.Values {
			if _, ok := on[name+"="+value]; !ok {
				v.add(id, RuleMatch, "uncovered: %s=%s", name, value)
			}
		}
	case OutputCount:
		if _, ok := on[name+"=0"]; !ok {
			v.add(id, RuleMatch, "uncovered: %s=0", name)
		}
		if _, ok := on[name+">0"]; !ok {
			v.add(id, RuleMatch, "uncovered: %s>0", name)
		}
	}
}
