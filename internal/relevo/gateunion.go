package relevo

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/fuad-daoud/relevo/internal/availability"
)

// gateUnion is the served gate source. A read is the server's ledger plus every
// entry of the host's own whose (kind, subject) the server's does not hold live,
// recomputed at every read, so a hidden host copy shows again once the server's
// expires. What is written or cleared through it is the server's alone.
type gateUnion struct {
	availability.GateStore
	host availability.GateStore
	// now is the runtime's own clock, so the view and its readers agree on what is
	// live.
	now func() time.Time
}

func (u gateUnion) Ledger() (availability.Ledger, error) {
	merged, err := u.GateStore.Ledger()
	if err != nil {
		return availability.Ledger{}, err
	}
	host, err := u.host.Ledger()
	if err != nil {
		// The host's own ledger reads as empty when unreadable rather than taking
		// the server's gates: the same rule every reader gives a ledger error.
		fmt.Fprintf(os.Stderr, "relevo: could not read host ledger: %v\n", err)
		return merged, nil
	}

	live := map[gateUnionSubject]bool{}
	for _, e := range merged.Prune(u.now()).Entries {
		live[gateUnionSubjectOf(e)] = true
	}
	for _, e := range host.Entries {
		if !live[gateUnionSubjectOf(e)] {
			merged.Entries = append(merged.Entries, e)
		}
	}
	for _, raw := range host.Other {
		if !containsRaw(merged.Other, raw) {
			merged.Other = append(merged.Other, raw)
		}
	}
	return merged, nil
}

// gateUnionSubject is the identity a double-count is decided on: one gate per
// kind and subject, whichever ledger it came from.
type gateUnionSubject struct {
	kind    availability.Kind
	subject string
}

func gateUnionSubjectOf(e availability.Entry) gateUnionSubject {
	return gateUnionSubject{kind: e.Kind, subject: e.Subject}
}

func containsRaw(raws []json.RawMessage, raw json.RawMessage) bool {
	for _, r := range raws {
		if string(r) == string(raw) {
			return true
		}
	}
	return false
}
