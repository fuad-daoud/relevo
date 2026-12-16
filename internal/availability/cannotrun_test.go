package availability

import (
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/candidate"
)

// TestACandidateThisHostCannotRunIsGatedWithTheReason: the reason is the whole
// text, because it is all the owner of a round sent from another machine sees.
func TestACandidateThisHostCannotRunIsGatedWithTheReason(t *testing.T) {
	t.Parallel()
	d := Deps{
		Candidates: candidateSet(t, testCandidatesJSON),
		Now:        func() time.Time { return baseTime },
		CannotRun: func(c candidate.Candidate) string {
			if c.Harness == "agy" {
				return "agy is not installed on this server"
			}
			return ""
		},
	}
	gates := GatesFrom(d, Ledger{})
	if len(gates) != 1 || gates[0].Token != testAgyRef || gates[0].Kind != CannotRun {
		t.Fatalf("gates = %+v, want agy alone", gates)
	}
	if got := GateText(gates[0].Kind, gates[0].Until, gates[0].Note); !strings.Contains(got, "agy is not installed on this server") {
		t.Errorf("GateText = %q, want the reason", got)
	}

	d.CannotRun = nil
	if gates := GatesFrom(d, Ledger{}); len(gates) != 0 {
		t.Errorf("gates = %+v, want none on a host that runs its own candidates", gates)
	}
}
