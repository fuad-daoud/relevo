package main

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/pairing"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/view"
)

// MachineServerCommand is a command the owner has to run on one server.
type MachineServerCommand struct {
	Server  string `json:"server"`
	Command string `json:"command"`
}

// serverCommands is the same command for each server, and never nil.
func serverCommands(servers []string, command string) []MachineServerCommand {
	out := make([]MachineServerCommand, 0, len(servers))
	for _, s := range servers {
		out = append(out, MachineServerCommand{Server: s, Command: command})
	}
	return out
}

// MachineRow is one machine of `machine list --json`. Name is empty for one whose join did
// not finish, and address for every machine that this one does not connect to.
type MachineRow struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
	State   string `json:"state"`
	// Sync says how the exchange with a paired machine stands, and the rest is that in parts:
	// how many changes this machine has not got from it, how many that one has not got, and why
	// nothing is exchanged.
	Sync     string `json:"sync"`
	SyncedAt string `json:"synced_at"`
	Behind   int64  `json:"behind"`
	Ahead    int64  `json:"ahead"`
	Problem  string `json:"problem"`
}

// MachineListDoc is `machine list --json`. Enroll names the servers that do not know this
// machine's new key yet.
type MachineListDoc struct {
	Machines []MachineRow           `json:"machines"`
	Enroll   []MachineServerCommand `json:"enroll"`
}

func machineListDocOf(machines []pairing.Machine, syncs []view.MachineStatus, toEnroll []string, key string) MachineListDoc {
	rows := make([]MachineRow, 0, len(machines))
	self := ""
	for _, m := range machines {
		row := MachineRow{ID: m.ID, Name: m.Name, Address: m.Address, State: string(m.State)}
		if i := slices.IndexFunc(syncs, func(s view.MachineStatus) bool { return s.ID == m.ID }); i >= 0 {
			s := syncs[i]
			row.Sync, row.Behind, row.Ahead, row.Problem = s.Sync(), s.Behind, s.Ahead, s.Problem
			if s.SyncedAt != nil {
				row.SyncedAt = s.SyncedAt.UTC().Format(time.RFC3339)
			}
		}
		rows = append(rows, row)
		if m.State == pairing.This {
			self = m.Name
		}
	}
	return MachineListDoc{
		Machines: rows,
		Enroll:   serverCommands(toEnroll, fmt.Sprintf("relevo serve enroll --label %s --key %q", self, key)),
	}
}

// MachineInviteDoc is `machine invite --json`. Command holds the one-time code. Moved names
// the machines that look for this one at its old address.
type MachineInviteDoc struct {
	Command   string   `json:"command"`
	Address   string   `json:"address"`
	ExpiresAt string   `json:"expires_at"`
	Reachable bool     `json:"reachable"`
	Moved     []string `json:"moved"`
}

func machineInviteDocOf(o pairing.Offered, reachable bool) MachineInviteDoc {
	return MachineInviteDoc{
		Command:   o.Command(),
		Address:   o.Address,
		ExpiresAt: o.ExpiresAt.UTC().Format(time.RFC3339),
		Reachable: reachable,
		Moved:     append([]string{}, o.Moved...),
	}
}

// MachineJoinDoc is `machine join --json`: the machine this one is paired with now.
type MachineJoinDoc struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
}

func machineJoinDocOf(p pairing.Peer) MachineJoinDoc {
	return MachineJoinDoc{ID: p.ID, Name: p.Name, Address: p.Address}
}

// MachineRenameDoc is `machine rename --json`.
type MachineRenameDoc struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	OldName string `json:"old_name"`
}

// MachineRemoveDoc is `machine remove --json`. Revoke is what takes the machine off each
// server of the settings.
type MachineRemoveDoc struct {
	ID     string                 `json:"id"`
	Name   string                 `json:"name"`
	Revoke []MachineServerCommand `json:"revoke"`
}

func machineRemoveDocOf(g pairing.Gone) MachineRemoveDoc {
	return MachineRemoveDoc{ID: g.ID, Name: g.Name, Revoke: serverCommands(g.Servers, "relevo serve revoke "+string(g.Client))}
}

// MachineCollectDoc is `machine collect --json`, one row for each server or machine asked.
type MachineCollectDoc struct {
	Sources []MachineCollected `json:"sources"`
}

// MachineCollected is what became of the old rounds of one source. Held were given up, so that
// it may delete them. Waiting are here, and stay there until the machines of waiting_for have
// them too. Error is why it was not asked to the end.
type MachineCollected struct {
	Name       string                  `json:"name"`
	Held       int                     `json:"held"`
	Waiting    int                     `json:"waiting"`
	WaitingFor []string                `json:"waiting_for"`
	Left       []MachineCollectLeft    `json:"left"`
	Problems   []MachineCollectProblem `json:"problems"`
	Error      string                  `json:"error"`
}

// MachineCollectLeft is how many rounds are not this machine's to take, for one reason.
type MachineCollectLeft struct {
	Reason string `json:"reason"`
	Rounds int    `json:"rounds"`
}

// MachineCollectProblem is a round that could not be taken.
type MachineCollectProblem struct {
	Binding string `json:"binding"`
	Round   int    `json:"round"`
	Reason  string `json:"reason"`
}

func machineCollectedOf(name string, got relevo.HistoryCollected, err error) MachineCollected {
	out := MachineCollected{
		Name: name, Held: got.Held, Waiting: got.Waiting, WaitingFor: append([]string{}, got.WaitingFor...),
		Left: []MachineCollectLeft{}, Problems: []MachineCollectProblem{},
	}
	for _, reason := range slices.Sorted(maps.Keys(got.Left)) {
		out.Left = append(out.Left, MachineCollectLeft{Reason: reason, Rounds: got.Left[reason]})
	}
	for _, p := range got.Problems {
		out.Problems = append(out.Problems, MachineCollectProblem{Binding: p.Binding, Round: p.Round, Reason: p.Reason})
	}
	if err != nil {
		out.Error = err.Error()
	}
	return out
}
