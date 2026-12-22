package main

import (
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/pairing"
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
}

// MachineListDoc is `machine list --json`. Enroll names the servers that do not know this
// machine's new key yet.
type MachineListDoc struct {
	Machines []MachineRow           `json:"machines"`
	Enroll   []MachineServerCommand `json:"enroll"`
}

func machineListDocOf(machines []pairing.Machine, toEnroll []string, key string) MachineListDoc {
	rows := make([]MachineRow, 0, len(machines))
	self := ""
	for _, m := range machines {
		rows = append(rows, MachineRow{ID: m.ID, Name: m.Name, Address: m.Address, State: string(m.State)})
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
