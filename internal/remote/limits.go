package remote

import "time"

// Limit is a usage limit that one of the asking client's rounds hit on the server and
// that has not ended there. An answer carries every one of them, each time: the machine
// knows those it has, so an answer that got lost is made good by the next.
type Limit struct {
	Provider string `json:"provider"`
	// Account is a login the round's settings named, "" for a provider the round used
	// without one. A limit of a login that only the server knows is never sent.
	Account string `json:"account,omitempty"`
	// Kind is availability.RateLimited. A client leaves one it does not know.
	Kind string `json:"kind"`
	// Binding is the name of the client's own binding whose round hit it.
	Binding string `json:"binding,omitempty"`
	// HitAt and Until are of the server's clock, as BindingView.LimitsAt is. No Until is
	// until a person clears it.
	HitAt time.Time `json:"hit_at"`
	Until time.Time `json:"until,omitzero"`
}
