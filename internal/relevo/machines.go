package relevo

import (
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/machinesync"
	"github.com/fuad-daoud/relevo/internal/view"
)

// MachineStatuses is how the exchange with each paired machine stands. One whose join did not
// finish, or that was taken out, is none.
func MachineStatuses(d *db.DB, now time.Time) ([]view.MachineStatus, error) {
	peers, err := d.Peers()
	if err != nil || len(peers) == 0 {
		return nil, err
	}
	lacks, err := machinesync.Lacks(d)
	if err != nil {
		return nil, err
	}
	var out []view.MachineStatus
	for _, p := range peers {
		m, _, err := d.KnownMachine(p.Machine)
		if err != nil {
			return nil, err
		}
		if m.PublicKey != "" && !m.Removed {
			out = append(out, view.MachineStatusOf(p, m.Name, lacks[p.Machine], now))
		}
	}
	return out, nil
}

// elsewhere is the live bindings of the owner's other machines.
func elsewhere(d *db.DB) (out []view.ElsewhereBinding, err error) {
	bindings, err := d.OtherMachinesBindings()
	if err != nil || len(bindings) == 0 {
		return nil, err
	}
	names, err := d.MachineNames()
	if err != nil {
		return nil, err
	}
	for _, b := range bindings {
		name := names[b.Machine]
		if name == "" {
			name = b.Machine
		}
		out = append(out, view.ElsewhereBindingOf(b, name))
	}
	return out, nil
}

// addMachines adds what `relevo status` alone says of the other machines. As with MachineReport,
// what cannot be read is left out.
func addMachines(rt Runtime, rep *view.Report, sc Scope) {
	d, err := rt.Store.DBIfExists()
	if err != nil || d == nil || sc.Named {
		return
	}
	now := time.Now()
	if rt.Now != nil {
		now = rt.Now()
	}
	rep.Machines, _ = MachineStatuses(d, now)
	if sc.All {
		rep.Elsewhere, _ = elsewhere(d)
	}
}
