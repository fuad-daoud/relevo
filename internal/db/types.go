// Package db is relevo's system of record: two SQLite files in
// <state root>/.stores, behind this package alone, which is the only
// place a driver is imported.
package db

import "time"

// An id is a text ULID minted by NewID unless its table says otherwise, and every time is time.Time in Go
// but RFC3339 UTC with millisecond precision in the db. Nullable columns are
// pointers on the Go side.

// Repo names a git repository by its normalised origin URL, its git common dir, or
// both.
type Repo struct {
	OriginURL *string
	CommonDir *string
}

// Session is one harness session that owned bindings. Its id is the MasterMind's.
type Session struct {
	ID                  string
	HarnessKind         string
	SessionID           string
	TranscriptLocator   string
	FirstSeen, LastSeen time.Time
}

// Round is one round's row, without the columns that repeat its binding's.
type Round struct {
	BindingID string
	Number    int
	StartedAt time.Time
	ClosedAt  *time.Time
	Outcome   string
	// NeedsOwner is why the round waits for the owner, nil when it does not. A binding
	// that is removed while its round waits leaves the reason there.
	NeedsOwner *string
	Candidate  *string
	// Account is the login the candidate's pool drew the round from; nil on
	// every round recorded on a host with no accounts.
	Account        *string
	Harness        *string
	Provider       *string
	Model          *string
	Mode           *string
	Actor          string
	Tier           *string
	Commits        *int
	Tree           *string
	GateResult     *string
	GateExit       *int
	GateDurationMS *int64
	InTokens       *int64
	CacheTokens    *int64
	WriteTokens    *int64
	OutTokens      *int64
	CostUSD        *float64
	CostBasis      *string
	ReportOutcome  *string
	Switches       int
	// QueueWaitMS is admitTS minus queuedTS in milliseconds, nil when the
	// round never queued or never reported.
	QueueWaitMS *int64
	// StartKind is 'local' on the host that ran the round, nil elsewhere.
	StartKind *string
	// RusageCPUMS and RusagePeakMemBytes copy the report entry's rusage,
	// nil when the report carried none. The remaining fields copy the
	// report rusage's base/burst sample, pressure stall totals and memory
	// event counts, nil when the report carried none of that measurement.
	RusageCPUMS        *int64
	RusagePeakMemBytes *int64
	RusageBaseBytes    *int64
	RusageBurstBytes   *int64
	RusageBurstSecs    *int64
	RusageCPUSomeUsec  *int64
	RusageCPUFullUsec  *int64
	RusageMemSomeUsec  *int64
	RusageMemFullUsec  *int64
	RusageIOSomeUsec   *int64
	RusageIOFullUsec   *int64
	RusageEvHigh       *int64
	RusageEvMax        *int64
	RusageEvOOMKill    *int64
}

// Event is one entry of a binding's log.
type Event struct {
	BindingID string
	Seq       int
	Round     int
	TS        time.Time
	Kind      string
	Direction string
	// Entry is the entry's JSON, without the facts below: they are about this machine
	// and change after the entry was written.
	Entry string

	Path        string
	Confirmed   bool
	DeliveredAt *time.Time
	Route       string
	AdmittedAt  *time.Time
}

// Filter is the shared query contract: the zero value of every field means
// "no constraint" on that field.
type Filter struct {
	Repo, Here, Feature, Ticket, Binding, MasterMind     string
	Harness, Provider, Model, Candidate                  string
	Outcome, ReportOutcome, State, GateResult, CostBasis string
	Round                                                int
	Since, Until                                         time.Time
	Archived                                             *bool
	Limit                                                int
	Newest                                               bool
}

type RoundRow struct {
	BindingID, BindingName              string
	Repo, Feature, Ticket               *string
	Number                              int
	StartedAt                           time.Time
	ClosedAt                            *time.Time
	Outcome                             string
	Actor                               string
	Candidate, Harness, Provider, Model *string
	// Account is the login the round's candidate pool drew from, nil when the
	// round recorded none. Tagged omitempty so an account-less round keeps the
	// history document it always had.
	Account                                       *string `json:"Account,omitempty"`
	Commits                                       *int
	Tree, GateResult                              *string
	CostUSD                                       *float64
	CostBasis                                     *string
	InTokens, CacheTokens, WriteTokens, OutTokens *int64
	ReportOutcome                                 *string
	Mode, Server                                  *string
	// DurationMS is *ClosedAt - StartedAt in milliseconds; nil when the
	// round has no closed_at (still open, or a source that records none).
	DurationMS *int64
	Switches   int
	Archived   bool
	ArchivedAt *time.Time
}

// BindingRow is one binding and a summary of its rounds.
type BindingRow struct {
	Binding
	ArchivedAt   *time.Time
	Rounds       int
	LastActivity time.Time
}

type Stats struct {
	Version     int
	SizeBytes   int64
	Rows        map[string]int
	NewestRound *time.Time
}

const (
	OutcomeReported     = "reported"
	OutcomeHalted       = "halted"
	OutcomeExited       = "exited"
	OutcomeSwitched     = "switched"
	OutcomeDoneNoReport = "done_no_report"
	OutcomeOpen         = "open"
)

func ValidOutcome(s string) bool {
	switch s {
	case OutcomeReported, OutcomeHalted, OutcomeExited, OutcomeSwitched, OutcomeDoneNoReport, OutcomeOpen:
		return true
	}
	return false
}
