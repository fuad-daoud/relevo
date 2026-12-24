package relevo

import (
	"fmt"
	"slices"
	"strings"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/machinesync"
)

// waitsFor is a round that is here whole and stays on its server until each paired machine
// has it too. That is no failure: the machine only has to come by, or to be removed.
type waitsFor struct {
	server   string
	machines []string
}

func (w *waitsFor) Error() string {
	return fmt.Sprintf("%s keeps it until %s has it too", w.server, strings.Join(w.machines, " and "))
}

// lacking returns the names of the paired machines that have not said yet that they have a
// round as it is here. This machine alone would take the round with it when it is lost.
func lacking(d *db.DB, recordID string, round int) ([]string, error) {
	paired, err := pairedMachines(d)
	if err != nil || len(paired) == 0 {
		return nil, err
	}
	var have, lack []string
	list, number, told, err := d.RoundTold(recordID, round)
	if err == nil && told {
		have, err = machinesync.Held(d, list, number)
	}
	if err != nil {
		return nil, err
	}
	for _, m := range paired {
		if !slices.Contains(have, m.Machine) {
			lack = append(lack, m.name)
		}
	}
	return lack, nil
}

// heldByAll is a waitsFor while a paired machine does not have the round yet.
func (c roundCollector) heldByAll(recordID string, round int) error {
	d, err := c.rt.Store.DB()
	if err != nil {
		return err
	}
	lack, err := lacking(d, recordID, round)
	if err != nil || len(lack) == 0 {
		return err
	}
	return &waitsFor{server: c.server, machines: lack}
}
