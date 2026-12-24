package view

import (
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/store"
)

// TestRenderStatusTellsWhatAServerStillKeeps pins the sentence about a round that did not
// come home, with bindings and without, and beside a gate.
func TestRenderStatusTellsWhatAServerStillKeeps(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 11, 1, 9, 5, 0, 0, time.Local)
	problems := []store.CollectProblem{
		{Server: "zen", Binding: "api", Round: 3, Reason: "001-x: no space left\n on device", Since: since},
		{Server: "mars", Reason: "server unreachable", Since: since},
	}
	want := "not collected\n" +
		"  zen  api round 3  since 2026-11-01 09:05  001-x: no space left on device\n" +
		"  mars  since 2026-11-01 09:05  server unreachable\n"
	gate := []availability.Gate{{Token: "agy/test/m", Kind: availability.RateLimited}}
	done := BindingStatus{Name: "api", State: string(store.StateDone), Display: "DONE"}
	for name, r := range map[string]Report{
		"no bindings":           {Uncollected: problems},
		"no bindings, a gate":   {Uncollected: problems, Gated: gate},
		"done bindings hidden":  HideDone(Report{Uncollected: problems, Bindings: []BindingStatus{done}}),
		"a binding and a gate":  {Uncollected: problems, Gated: gate, Bindings: []BindingStatus{done}},
		"a binding and no gate": {Uncollected: problems, Bindings: []BindingStatus{done}},
	} {
		if got := RenderStatus(r); !strings.Contains(got, want) {
			t.Errorf("%s:\n%s\nwant in it:\n%s", name, got, want)
		}
	}
	if got := RenderStatus(Report{Bindings: []BindingStatus{done}}); strings.Contains(got, "not collected") {
		t.Errorf("with nothing to tell:\n%s", got)
	}
}
