package view

import (
	"fmt"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/machinesync"
	"github.com/fuad-daoud/relevo/internal/store"
)

// MachineStatus is how the exchange with one paired machine stands.
type MachineStatus struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// SyncedAt is when the two last had nothing left to give each other, nil before the first
	// time. It is saved once a minute, so it is that much older than the truth at most.
	SyncedAt *time.Time `json:"synced_at,omitempty"`
	// SyncedAgo is the age of that, as text.
	SyncedAgo string `json:"synced_ago,omitempty"`
	// Behind is how many changes that machine has and this one has not, and Ahead the reverse.
	Behind int64 `json:"behind"`
	Ahead  int64 `json:"ahead"`
	// Skew is how far the clock of that machine is ahead of the one here, for doctor.
	Skew time.Duration `json:"-"`
	// Problem is why nothing is exchanged, where the owner has to do something for it. A machine
	// that is away has none.
	Problem string `json:"problem,omitempty"`
}

// MachineStatusOf is the status of a peer that lacks some changes of this machine. Its name was
// chosen over there, so it does not pass as it came.
func MachineStatusOf(p db.Peer, name string, lacks int64, now time.Time) MachineStatus {
	if name = oneLine(name); name == "" {
		name = p.Machine
	}
	m := MachineStatus{ID: p.Machine, Name: name, Behind: p.Behind, Ahead: lacks, Skew: p.Skew, Problem: machineProblem(p.PeerSync, name)}
	if !p.SyncedAt.IsZero() {
		m.SyncedAt, m.SyncedAgo = &p.SyncedAt, AgeText(now.Sub(p.SyncedAt))
	}
	return m
}

func machineProblem(s db.PeerSync, name string) string {
	switch {
	case s.Version != 0 && s.Version < changes.SyncVersion:
		return fmt.Sprintf("upgrade %s: it speaks sync %d, this machine %d", name, s.Version, changes.SyncVersion)
	case s.Version > changes.SyncVersion:
		return fmt.Sprintf("upgrade this machine: it speaks sync %d, %s %d", changes.SyncVersion, name, s.Version)
	}
	switch s.Error {
	case "":
		return ""
	case machinesync.WordOldCopy:
		return fmt.Sprintf("the data of %s is an old copy and is not exchanged: run `relevo machine renew` there", name)
	case machinesync.WordClock:
		return "nothing is exchanged: " + ClockApart(name, s.Skew)
	case machinesync.WordRefused:
		return fmt.Sprintf("%s does not know this machine any more: see docs/machines.md", name)
	}
	return fmt.Sprintf("the exchange with %s failed: the logs of the two daemons say why", name)
}

// ClockApart is the sentence for a clock that is not the one here.
func ClockApart(name string, ahead time.Duration) string {
	if ahead < 0 {
		return fmt.Sprintf("the clock of %s is %s behind the one here", name, AgeText(-ahead))
	}
	return fmt.Sprintf("the clock of %s is %s ahead of the one here", name, AgeText(ahead))
}

// Sync is the status as one text.
func (m MachineStatus) Sync() string {
	parts := []string{"never synced"}
	if m.SyncedAt != nil {
		parts[0] = "synced " + m.SyncedAgo + " ago"
	}
	if m.Behind > 0 {
		parts = append(parts, fmt.Sprintf("%d behind", m.Behind))
	}
	if m.Ahead > 0 {
		parts = append(parts, fmt.Sprintf("%d to send", m.Ahead))
	}
	if m.Problem != "" {
		parts = append(parts, m.Problem)
	}
	return strings.Join(parts, ", ")
}

// ElsewhereBinding is a binding that another machine writes. It has no more than that one told.
type ElsewhereBinding struct {
	// Name begins with the name of the machine, as `relevo show` takes it.
	Name    string `json:"name"`
	Round   int    `json:"round"`
	State   string `json:"state"`
	Display string `json:"display"`
}

func ElsewhereBindingOf(b db.Binding, machine string) ElsewhereBinding {
	return ElsewhereBinding{
		Name: oneLine(machine + "/" + b.Name), Round: b.Round, State: oneLine(b.State), Display: DisplayState(store.State(b.State)),
	}
}

// writeMachines renders the block of the paired machines, after that of their bindings.
func writeMachines(sb *strings.Builder, r Report) {
	for _, b := range r.Elsewhere {
		fmt.Fprintf(sb, "%-49s round %-3d %s\n", b.Name, b.Round, b.Display)
	}
	if len(r.Machines) == 0 {
		return
	}
	sb.WriteString("machines\n")
	for _, m := range r.Machines {
		fmt.Fprintf(sb, "  %-14s %s\n", m.Name, m.Sync())
	}
}
