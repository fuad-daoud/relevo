package doctor

import (
	"fmt"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/machinesync"
	"github.com/fuad-daoud/relevo/internal/view"
)

// exchangeChecks are the rows about this machine and the owner's other ones. Each is a row only
// where it has news, or where nobody can tell: most machines never exchange anything.
func exchangeChecks(d *db.DB) (out []Check) {
	row := func(name, unread, detail string, news bool, err error) {
		c := Check{Name: name, Severity: SevWarn, Detail: detail}
		if err != nil {
			c.Detail, c.ProbeFailed = unread+" cannot be read: "+err.Error(), true
		}
		if err != nil || news {
			out = append(out, c)
		}
	}
	old, err := d.OldCopy()
	row("old copy", "whether this data is an old copy", view.OldCopy, old, err)
	stopped, err := machinesync.Stopped(d)
	row("stopped changes", "which changes are not exchanged", "", false, err)
	for _, sentence := range stopped {
		row("stopped changes", "", sentence, true, nil)
	}
	cut, err := d.MachinesCutOff()
	row("removed machine", "whether a removed machine's changes are passed on", "", false, err)
	for _, m := range cut {
		// The id, as a new machine may have the name.
		row("removed machine", "", fmt.Sprintf("this machine has changes of %s that the other machines do not get; "+
			"to pass them on, run `relevo machine remove %s` here as well", m.Name, m.ID), true, nil)
	}
	news, err := machineNews(d)
	row("machines", "how the exchange with the other machines stands", "", false, err)
	for _, sentence := range news {
		row("machines", "", sentence, true, nil)
	}
	_, err = d.Conflicts()
	row("setting conflicts", "a setting conflict", "", false, err)
	return out
}
