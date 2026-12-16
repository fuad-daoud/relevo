package availability

import (
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/store"
)

// Deps is what the gate, probe and limit code reads from its caller: the store
// that serialises writes, the configured candidates, the gate and latency
// records, the clock, the roles checker and the account pools. A nil field
// means that facility is not configured and reads as empty.
type Deps struct {
	Store      *store.Store
	Candidates *candidate.Set
	// Accounts is the configured login pool. Empty on every host with no
	// accounts, where a gate is a bare group and nothing here changes.
	Accounts account.Set
	Gates    db.KV
	// History is where the availability_event and latency_sample rows are written,
	// read and pruned. Nil means this machine keeps no stores, so it records no
	// history rows and reads an empty history.
	History      *db.DB
	Now          func() time.Time
	Roles        harness.RoleChecker
	RoleRegistry func() *roles.Registry
	// Local is what a gate's write stamp is recorded in, with the ledger and in its
	// transaction. Nil when Gates is not this machine's own ledger: the serve-wide
	// one is not, so a write there is stamped nowhere.
	Local *db.DB
	// InFlight counts the rounds live on each candidate token, leaving out the
	// binding named by except. Nil means no count is available, so every
	// candidate reads as under its cap.
	InFlight func(except string) map[string]int
	// InFlightExcept names the binding whose own round must not count against
	// its own candidate: the one being replaced, not started.
	InFlightExcept string
	// CannotRun says why this host cannot run a candidate at all, "" when it
	// can. Nil, as on every runtime that uses its own candidates, gates nothing.
	CannotRun func(candidate.Candidate) string
	// NotesTravel says a gate's note is read on another machine, so it must not
	// name a path of this one.
	NotesTravel bool
}
