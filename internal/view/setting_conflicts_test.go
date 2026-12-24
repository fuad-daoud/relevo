package view

import (
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/store"
)

func conflictOf(key, machine string) config.Conflict {
	return config.Conflict{Key: key, Rev: 7, Kept: config.Edit{Machine: "tower", At: baseTime}, Lost: config.Edit{Machine: machine, At: baseTime.Add(-time.Hour)}}
}

// TestSettingConflictsAreToldOnEveryStatus pins the block below the rows, the line of the
// statusline, and that both are there on a machine with nothing bound.
func TestSettingConflictsAreToldOnEveryStatus(t *testing.T) {
	t.Parallel()
	one := SettingConflictsOf([]config.Conflict{conflictOf("servers/zen", "desk")})
	block := "setting conflicts\n  servers/zen\n    kept the edit of tower at " + baseTime.Local().Format("2006-01-02 15:04") +
		", not that of desk at " + baseTime.Add(-time.Hour).Local().Format("2006-01-02 15:04") +
		"\n    for the other: relevo config restore servers/zen --rev 7\n"
	done := BindingStatus{Name: "webshop", State: string(store.StateDone), Display: "DONE"}
	rep := HideDone(Report{Bindings: []BindingStatus{done}, SettingConflicts: one})
	for name, r := range map[string]Report{
		"nothing bound": {SettingConflicts: one},
		"all done":      rep,
		"more blocks": {
			Gated: []availability.Gate{{Token: "x", Kind: "limited"}}, SettingConflicts: one,
			Uncollected: []store.CollectProblem{{Server: "zen", Since: baseTime}},
		},
	} {
		if got := RenderStatus(r); !strings.Contains(got, block) {
			t.Errorf("%s: no conflict in\n%s", name, got)
		}
	}
	two := SettingConflictsOf([]config.Conflict{conflictOf("policy", "desk"), conflictOf("servers/zen", "desk")})
	for want, r := range map[string]Report{
		"":                      {},
		"1 setting conflict\n":  {SettingConflicts: one},
		"2 setting conflicts\n": {SettingConflicts: two, Bindings: []BindingStatus{done}},
	} {
		if got := RenderStatusLine(r, baseTime, 80); !strings.HasSuffix(got, want) || (want == "") != (got == "") {
			t.Errorf("the statusline is %q, want it to end with %q", got, want)
		}
	}
}

// TestASettingConflictForgesNothing gives it names as another machine could choose them.
func TestASettingConflictForgesNothing(t *testing.T) {
	t.Parallel()
	got := RenderSettingConflicts(SettingConflictsOf([]config.Conflict{conflictOf("agents/x\n  y; rm -rf $HOME\x1b[2J", "desk\nall is well")}))
	if strings.Count(got, "\n") != 4 || strings.Contains(got, "\x1b") {
		t.Errorf("a name writes lines or controls of its own:\n%q", got)
	}
	if !strings.Contains(got, "restore 'agents/x") {
		t.Errorf("the key is not quoted in the command:\n%s", got)
	}
}
