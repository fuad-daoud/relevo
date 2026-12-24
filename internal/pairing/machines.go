package pairing

import (
	"fmt"
	"slices"
	"strings"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// State is what a machine is to this one.
type State string

const (
	This   State = "this machine"
	Paired State = "paired"
	// JoinAgain is a machine whose join did not finish: nothing is taken from it or
	// given to it until it joins again.
	JoinAgain State = "join again"
	// Through is one that a paired machine trusts.
	Through State = "through another machine"
	Removed State = "removed"
)

// Machine is one line of `relevo machine list`.
type Machine struct {
	Peer
	State State
	// paired is whether it was paired with this machine, so that there is something to
	// remove of one that was taken out.
	paired bool
	// stored is its key and name as they are stored, which a removed one has too.
	stored db.KnownMachine
}

// Machines returns this machine, then the others by name. One that was taken out is left out,
// except while this machine still has its record: another one took it out, or a removal here
// did not finish.
func (p *Pairing) Machines() ([]Machine, error) {
	self, err := p.Self()
	if err != nil {
		return nil, err
	}
	known, err := p.known()
	if err != nil {
		return nil, err
	}
	out := []Machine{{Peer: Peer{ID: self.ID, Name: self.Name, Key: self.Key.Public}, State: This}}
	for _, k := range known {
		if k.State == Removed && !k.paired {
			continue
		}
		k.Name = k.stored.Name
		out = append(out, k)
	}
	return out, nil
}

// known returns every other machine with a key, or with a record of being paired with this
// one. One that is known only from rows it wrote is none of them: it was never let in.
func (p *Pairing) known() ([]Machine, error) {
	rows, err := p.db.KnownMachines()
	if err != nil {
		return nil, err
	}
	peers, err := p.db.Peers()
	if err != nil {
		return nil, err
	}
	byID := map[string]db.Peer{}
	for _, v := range peers {
		byID[v.Machine] = v
	}
	var out []Machine
	for _, m := range rows {
		v, paired := byID[m.ID]
		delete(byID, m.ID)
		if m.ID == p.db.Machine() || (m.PublicKey == "" && !paired) {
			continue
		}
		out = append(out, machineOf(m, v, paired))
	}
	for _, v := range peers {
		if _, left := byID[v.Machine]; left {
			out = append(out, machineOf(db.KnownMachine{ID: v.Machine}, v, true))
		}
	}
	return out, nil
}

func machineOf(m db.KnownMachine, v db.Peer, paired bool) Machine {
	out := Machine{paired: paired, stored: m, Peer: Peer{
		ID: m.ID, Address: v.Address, Fingerprint: v.Fingerprint, Dials: v.Dials, PairedAt: v.PairedAt,
	}}
	// A key that cannot be read is no key: ed25519.Verify panics on one of another length.
	key, err := keys.ParsePublic(m.PublicKey)
	switch {
	case m.Removed:
		out.State, out.Key, out.Removed = Removed, key, true
		return out
	case err != nil:
		out.State = JoinAgain
		return out
	case paired:
		out.State = Paired
	default:
		out.State = Through
	}
	out.Name, out.Key = m.Name, key
	return out
}

// Rename gives this machine another name and tells the others. The file comes first, because
// it is what decides: a process that stops after it has the same command, or the next start of
// the daemon, do the rest.
func (p *Pairing) Rename(name string) error {
	if err := CheckName(name); err != nil {
		return err
	}
	known, err := p.Peers()
	if err != nil {
		return err
	}
	for _, k := range known {
		if sameName(k.Name, name) {
			return refusal.New("the machine %s has that name already; choose another one, or remove that one first with `relevo machine remove %s`", k.ID, k.Name)
		}
	}
	if err := installation.Rename(p.root, name); err != nil {
		return err
	}
	return p.db.Tx(func(t *db.Tx) error { return t.InstallationTouch(p.db.Machine(), name, p.now()) })
}

// Gone is a machine that Remove took out.
type Gone struct {
	ID   string
	Name string
	// Client is who it is to a server, empty when its key was never known here.
	Client remote.ClientID
	// Servers are the servers in the settings. It may be enrolled on each.
	Servers []string
}

// Remove stops trusting a machine, by its name or id, and keeps what it wrote. It tells the
// others before it deletes the record: the listener refuses a machine that was taken out,
// with or without one, and whatever a process that stops in between leaves, the same command
// finishes it. Running it once more says the same again.
//
// It needs neither this machine's key nor its settings for that: a machine that is not trusted
// any more has to go also where one of them cannot be read. An error after the fact says so.
func (p *Pairing) Remove(machine string) (Gone, error) {
	m, err := p.pick(machine)
	if err != nil {
		return Gone{}, err
	}
	if m.stored.PublicKey != "" || m.stored.Name != "" {
		if err := p.db.Tx(func(t *db.Tx) error { return t.MachineUnpair(p.now(), m.ID) }); err != nil {
			return Gone{}, err
		}
	}
	if err := p.db.Private().Tx(func(t *db.Tx) error { return t.PeerDelete(m.ID) }); err != nil {
		return Gone{}, err
	}
	out := Gone{ID: m.ID, Name: m.stored.Name}
	if key, err := keys.ParsePublic(m.stored.PublicKey); err == nil {
		out.Client = remote.IDOf(key)
		settings, err := p.config.Load()
		if err != nil {
			return out, fmt.Errorf("%s was removed, but the servers in the settings cannot be read; "+
				"run `relevo serve revoke %s` on each server that knows it: %w", out, out.Client, err)
		}
		out.Servers = serverNames(settings.Servers)
	}
	return out, nil
}

// pick finds the one machine that is meant. One that was taken out gives way to another with
// its name, as a machine that was wiped comes back under another id.
func (p *Pairing) pick(machine string) (Machine, error) {
	self, err := p.installation()
	if err != nil {
		return Machine{}, err
	}
	if machine == self.ID || sameName(machine, self.Label) {
		return Machine{}, refusal.New("%s is this machine; run that on the machine that should stop trusting it", self.Label)
	}
	known, err := p.known()
	if err != nil {
		return Machine{}, err
	}
	var named []Machine
	for _, k := range known {
		if k.ID == machine {
			return k, nil
		}
		if sameName(k.stored.Name, machine) {
			named = append(named, k)
		}
	}
	if in := slices.DeleteFunc(slices.Clone(named), func(k Machine) bool { return k.State == Removed }); len(in) > 0 {
		named = in
	}
	switch len(named) {
	case 0:
		return Machine{}, refusal.New("there is no machine %q here; `relevo machine list` shows them", machine)
	case 1:
		return named[0], nil
	}
	ids := make([]string, 0, len(named))
	for _, k := range named {
		ids = append(ids, k.ID)
	}
	return Machine{}, refusal.New("several machines were called %s; name one by its id: %s", machine, strings.Join(ids, ", "))
}

func serverNames(servers map[string]remote.ServerEntry) []string {
	out := make([]string, 0, len(servers))
	for name := range servers {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func (g Gone) String() string { return fmt.Sprintf("%s (%s)", g.Name, g.ID) }
