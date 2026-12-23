package entry

import (
	"encoding/json"

	"github.com/fuad-daoud/relevo/internal/hlc"
)

// The value of each kind. Stamps are text, because a reader that keeps numbers as
// floating point would round one.

// Edit names one edit of an item.
type Edit struct {
	Stamp   hlc.Stamp `json:"stamp,string"`
	Machine string    `json:"machine"`
}

// Newer reports whether this edit holds against another one. Of two with one stamp that of the
// higher machine does, so every machine keeps the same.
func (a Edit) Newer(b Edit) bool {
	return a.Stamp > b.Stamp || (a.Stamp == b.Stamp && a.Machine > b.Machine)
}

// Setting is the value of one item of the settings. Its key is the item's.
type Setting struct {
	// Value is null exactly when the item was removed.
	Value   Text      `json:"value"`
	Removed bool      `json:"removed"`
	Stamp   hlc.Stamp `json:"stamp,string"`
	// Replaced is the edit this one was made over, nil for a new item. Two edits that
	// replaced the same one were made without knowing of each other.
	Replaced *Edit `json:"replaced"`
}

// Limit is the value of the usage limits on one subject. Its key is "scope/subject".
type Limit struct {
	Provider string    `json:"provider"`
	Account  string    `json:"account"`
	Entries  Text      `json:"entries"`
	Cleared  bool      `json:"cleared"`
	Stamp    hlc.Stamp `json:"stamp,string"`
}

// Project is the value of a repository, whose id is the key.
type Project struct {
	OriginURL string    `json:"origin_url"`
	Label     string    `json:"label"`
	Consent   string    `json:"consent"`
	ConsentAt string    `json:"consent_at"`
	Stamp     hlc.Stamp `json:"stamp,string"`
	FirstSeen string    `json:"first_seen"`
}

// Binding is the value of a binding, whose id is the key. The names are those of the
// columns.
type Binding struct {
	Name         string `json:"name"`
	Project      string `json:"project"`
	ProjectURL   string `json:"project_url"`
	Feature      string `json:"feature"`
	Ticket       string `json:"ticket"`
	State        string `json:"state"`
	Round        int    `json:"round"`
	MasterMindID string `json:"mastermind_id"`
	Server       string `json:"server"`
	CreatedAt    string `json:"created_at"`
	FinishedAt   string `json:"finished_at"`
	LinkMachine  string `json:"link_machine"`
	LinkID       string `json:"link_id"`
	Doc          Text   `json:"doc"`
	// Removed is when it left the live list, empty while it is on it.
	Removed string `json:"removed"`
}

// Phase is how far a round had come when its entry was made.
type Phase string

const (
	PhaseStarted    Phase = "started"
	PhaseNeedsOwner Phase = "needs_owner"
	PhaseFinished   Phase = "finished"
	// PhaseLater is news of a round that finished before.
	PhaseLater Phase = "later"
)

// Round is the value of a round. Its key is "binding id/number".
type Round struct {
	Phase Phase `json:"phase"`
	// Row is the round's columns by name, without those that repeat its binding's: the
	// binding's own entry tells them, for all its rounds at once.
	Row json.RawMessage `json:"row"`
	// Events and Files are the whole log and every file of a round that is finished.
	Events []Event `json:"events,omitempty"`
	Files  []File  `json:"files,omitempty"`
}

// Event is one entry of a binding's log.
type Event struct {
	Seq   int  `json:"seq"`
	Entry Text `json:"entry"`
}

// File is one file of a round. Hash is the name of its contents.
type File struct {
	Name  string `json:"name"`
	Hash  string `json:"hash"`
	Bytes int64  `json:"bytes"`
	MTime string `json:"mtime"`
}

// Chain is the value of a chain, whose id is the key. The names are those of the columns.
type Chain struct {
	Name            string `json:"name"`
	Status          string `json:"status"`
	Reason          string `json:"reason"`
	Phase           string `json:"phase"`
	Step            string `json:"step"`
	Parent          string `json:"parent"`
	Plan            int    `json:"plan"`
	Plans           int    `json:"plans"`
	Corrections     int    `json:"corrections"`
	AwaitingMember  string `json:"awaiting_member"`
	AwaitingRound   int    `json:"awaiting_round"`
	Workflow        Text   `json:"workflow"`
	State           Text   `json:"state"`
	Settings        Text   `json:"settings"`
	Builder         string `json:"builder"`
	Reviewer        string `json:"reviewer"`
	Planner         string `json:"planner"`
	Security        string `json:"security"`
	Base            string `json:"base"`
	Branch          string `json:"branch"`
	Project         string `json:"project"`
	Feature         string `json:"feature"`
	Ticket          string `json:"ticket"`
	Server          string `json:"server"`
	MasterMindID    string `json:"mastermind_id"`
	PlanStartCommit string `json:"plan_start_commit"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
	// Removed is when it left the live list, empty while it is on it.
	Removed string        `json:"removed"`
	Members []ChainMember `json:"members"`
	Events  []ChainEvent  `json:"events"`
	Checks  []ChainCheck  `json:"checks"`
}

type ChainMember struct {
	Binding string `json:"binding"`
	Actor   string `json:"actor"`
	Seq     int    `json:"seq"`
}

type ChainEvent struct {
	Seq    int    `json:"seq"`
	TS     string `json:"ts"`
	Phase  string `json:"phase"`
	Step   string `json:"step"`
	Member string `json:"member"`
	Round  int    `json:"round"`
	Event  Text   `json:"event"`
	Action Text   `json:"action"`
	Reason string `json:"reason"`
	Plan   int    `json:"plan"`
}

// ChainCheck is one run of a check. Its process and the place of its log are about the
// machine that ran it, and no part of this.
type ChainCheck struct {
	Run        int    `json:"run"`
	Step       string `json:"step"`
	Visit      int    `json:"visit"`
	Command    string `json:"command"`
	Attempt    int    `json:"attempt"`
	Result     string `json:"result"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
	Note       string `json:"note"`
	CreatedAt  string `json:"created_at"`
}

// The states of a machine.
const (
	MachinePresent = "present"
	MachineRemoved = "removed"
)

// Machine is the value of a machine, whose id is the key.
type Machine struct {
	Name      string `json:"name"`
	PublicKey string `json:"public_key"`
	State     string `json:"state"`
	// Through is, for a removed machine, the last number accepted of its list, by the id of that.
	Through map[string]int64 `json:"through"`
}
