package workflow

import "embed"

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
