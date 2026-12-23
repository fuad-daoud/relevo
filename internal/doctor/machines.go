package doctor

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/view"
)

// clockApart is how far two clocks may be apart: of two edits of one setting the later one wins,
// so a clock that is wrong by more decides it wrongly.
const clockApart = time.Minute

// machineNews is what is wrong with the paired machines, a sentence for each thing.
func machineNews(d *db.DB) (out []string, err error) {
	all, err := relevo.MachineStatuses(d, time.Now())
	if err != nil || len(all) == 0 {
		return nil, err
	}
	catchingUp := false
	for _, m := range all {
		catchingUp = catchingUp || m.Behind > 0
		switch {
		case m.Problem != "":
			out = append(out, m.Problem)
		case m.Skew.Abs() > clockApart:
			out = append(out, view.ClockApart(m.Name, m.Skew)+", so the wrong one of two edits of a setting can win")
		}
	}
	if catchingUp {
		return out, nil // what no change names yet may still come
	}
	untold, err := d.UntoldBindings()
	if err != nil {
		return nil, err
	}
	names, err := d.MachineNames()
	for _, id := range slices.Sorted(maps.Keys(untold)) {
		name := names[id]
		if name == "" {
			name = id
		}
		out = append(out, fmt.Sprintf("%d binding(s) of %s came here through an older relevo and are not among its changes: "+
			"no other machine gets them from this one", untold[id], name))
	}
	return out, err
}
