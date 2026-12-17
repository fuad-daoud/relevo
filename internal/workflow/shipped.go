package workflow

import (
	"bytes"
	"embed"
	"encoding/json"
)

// The params are the only values a CLI flag changes. An empty gate checks
// nothing, so a repository without one still runs, and an empty cleanup_round or
// cleanup_chain cleans nothing up.
//
//go:embed shipped/default.json shipped/direct-fix.json
var shippedFS embed.FS

// Default returns the shipped default workflow. It panics only when the
// embedded definition does not parse, which is a build defect.
func Default() Definition {
	def, ok := Shipped("default")
	if !ok {
		panic("workflow: the shipped default does not parse")
	}
	return def
}

func ShippedSeeds() []string {
	return []string{"repair", "review", "correct", "scan", "fix", "fix-direct"}
}

// ShippedNames are the workflows there are, in the order a refusal names them.
func ShippedNames() []string { return []string{"default", "direct-fix"} }

// Shipped returns the shipped workflow with the given name, or false when no
// shipped file carries it.
func Shipped(name string) (Definition, bool) {
	data, err := shippedFS.ReadFile("shipped/" + name + ".json")
	if err != nil {
		return Definition{}, false
	}
	def, err := Parse(data)
	if err != nil {
		return Definition{}, false
	}
	return def, true
}

// IsShipped reports whether def is one of the shipped workflows, by name.
func IsShipped(def Definition) bool {
	_, ok := Shipped(def.Name)
	return ok
}

// IsAsShipped reports whether def is the shipped workflow of its name with nothing
// changed but the values of its params, and its empty cleanup steps left out or not.
// What a step may cost is bounded by the params alone, so a definition of another
// machine has to be held to more than its name. The description says nothing about
// what runs, so it may differ.
func IsAsShipped(def Definition) bool {
	shipped, ok := Shipped(def.Name)
	if !ok {
		return false
	}
	shipped.Description = def.Description
	for name, p := range shipped.Params {
		// One that def leaves out stays, so the comparison finds it, unless the cut of
		// the empty cleanup steps takes it out too.
		if given, ok := def.Params[name]; ok && given.Kind == p.Kind {
			shipped.Params[name] = given
		}
	}
	return sameDefinition(def, shipped) || sameDefinition(def, PruneEmptyCleanup(shipped))
}

func sameDefinition(a, b Definition) bool {
	one, err := json.Marshal(a)
	if err != nil {
		return false
	}
	two, err := json.Marshal(b)
	return err == nil && bytes.Equal(one, two)
}
