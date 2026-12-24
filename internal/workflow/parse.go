package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
)

// Parse reads the definition a chain stores or a client posts. A part this
// release does not know is left out rather than refused, so a chain an earlier
// release ran still shows.
func Parse(data []byte) (Definition, error) {
	var def Definition
	if err := json.Unmarshal(data, &def); err != nil {
		return Definition{}, fmt.Errorf("workflow: %w", err)
	}
	return def, nil
}

// CannotRun says why a stored or posted definition cannot take a step, or ""
// when it can. A custom definition has nothing left that checked its graph, and
// one with a part Parse left out would run as a different workflow than the one
// written down.
func CannotRun(data []byte) string {
	def, err := Parse(data)
	if err != nil {
		return err.Error()
	}
	if !IsShipped(def) {
		return fmt.Sprintf("workflow %q is a custom one, which relevo no longer runs", def.Name)
	}
	var written, read any
	own, err := json.Marshal(def)
	if err == nil {
		err = errors.Join(json.Unmarshal(data, &written), json.Unmarshal(own, &read))
	}
	if err != nil || !covers(read, written) {
		return fmt.Sprintf("workflow %q has parts this relevo cannot run", def.Name)
	}
	return ""
}

// covers reports whether read holds every part written does. A null part says
// nothing, so it needs no match.
func covers(read, written any) bool {
	switch w := written.(type) {
	case nil:
		return true
	case map[string]any:
		r, ok := read.(map[string]any)
		for key, part := range w {
			ok = ok && covers(r[key], part)
		}
		return ok
	}
	return reflect.DeepEqual(read, written)
}
