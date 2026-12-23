package view

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
)

// TestAMachineIsOneLine pins what is said of a paired machine in each state. A name with a line
// break makes no second line.
func TestAMachineIsOneLine(t *testing.T) {
	t.Parallel()
	synced := db.PeerSync{SyncedAt: baseTime.Add(-2 * time.Minute), Version: 1}
	with := func(change func(*db.PeerSync)) db.PeerSync {
		s := synced
		change(&s)
		return s
	}
	for _, c := range []struct {
		name  string
		sync  db.PeerSync
		lacks int64
		want  string
	}{
		{"zen", db.PeerSync{}, 4, "  zen            never synced, 4 to send\n"},
		{"zen", synced, 0, "  zen            synced 2m ago\n"},
		{"zen", with(func(s *db.PeerSync) { s.Behind = 3 }), 1, "  zen            synced 2m ago, 3 behind, 1 to send\n"},
		{"zen", with(func(s *db.PeerSync) { s.Skew = 2 * time.Minute }), 0, "  zen            synced 2m ago\n"},
		{"zen", with(func(s *db.PeerSync) { s.Version = 2 }), 0, "  zen            synced 2m ago, upgrade this machine: it speaks sync 1, zen 2\n"},
		{"zen", with(func(s *db.PeerSync) { s.Error = "old copy" }), 0, "  zen            synced 2m ago, the data of zen is an old copy and is not exchanged: run `relevo machine renew` there\n"},
		{"zen", with(func(s *db.PeerSync) { s.Error, s.Skew = "clock", -time.Hour }), 0, "  zen            synced 2m ago, nothing is exchanged: the clock of zen is 1h 0m behind the one here\n"},
		{"zen", with(func(s *db.PeerSync) { s.Error = "refused" }), 0, "  zen            synced 2m ago, zen does not know this machine any more: see docs/machines.md\n"},
		{"zen", with(func(s *db.PeerSync) { s.Error = "failed" }), 0, "  zen            synced 2m ago, the exchange with zen failed: the logs of the two daemons say why\n"},
		{"a\nb", synced, 0, "  a�b            synced 2m ago\n"},
		{"", synced, 0, "  01ZEN          synced 2m ago\n"},
	} {
		m := MachineStatusOf(db.Peer{Machine: "01ZEN", PeerSync: c.sync}, c.name, c.lacks, baseTime)
		if got := RenderStatus(Report{Machines: []MachineStatus{m}}); got != "no bindings\nmachines\n"+c.want {
			t.Errorf("%q with %+v:\n%swant\n%s", c.name, c.sync, got, c.want)
		}
	}
	if got := ClockApart("zen", 90*time.Second); got != "the clock of zen is 1m ahead of the one here" {
		t.Errorf("ClockApart = %q", got)
	}
}

// TestTheOlderVersionIsNamed pins the sentence for a machine that has to be upgraded, whichever
// it is.
func TestTheOlderVersionIsNamed(t *testing.T) {
	t.Parallel()
	for version, want := range map[int]string{
		-1: "upgrade zen: it speaks sync -1, this machine 1",
		0:  "", // it did not say yet
		1:  "",
		2:  "upgrade this machine: it speaks sync 1, zen 2",
	} {
		if got := machineProblem(db.PeerSync{Version: version}, "zen"); got != want {
			t.Errorf("of version %d it says %q, want %q", version, got, want)
		}
	}
}

// TestBindingsElsewhereAreApart renders those of other machines below this machine's own, keeps
// both blocks when the finished rows are hidden, and leaves the status line without them.
func TestBindingsElsewhereAreApart(t *testing.T) {
	t.Parallel()
	rep := Report{
		Machines:  []MachineStatus{{ID: "01ZEN", Name: "zen"}},
		Elsewhere: []ElsewhereBinding{ElsewhereBindingOf(db.Binding{Name: "api", Round: 3, State: string(store.StateNeedsYou)}, "zen")},
	}
	hidden := HideDone(rep)
	want := "no bindings\nzen/api" + strings.Repeat(" ", 42) + " round 3   NEEDS YOU\nmachines\n  zen            never synced\n"
	if got := RenderStatus(hidden); got != want {
		t.Errorf("it renders\n%swant\n%s", got, want)
	}
	if got := RenderStatusLine(rep, baseTime, 80); got != "" {
		t.Errorf("the status line says %q", got)
	}
	raw, err := json.Marshal(rep)
	if want := `{"bindings":null,"machines":[{"id":"01ZEN","name":"zen","behind":0,"ahead":0}],"elsewhere":[{"name":"zen/api","round":3,"state":"needs_you","display":"NEEDS YOU"}]}`; err != nil || string(raw) != want {
		t.Errorf("the document is %s, %v, want %s", raw, err, want)
	}
	if raw, err := json.Marshal(Report{}); err != nil || string(raw) != `{"bindings":null}` {
		t.Errorf("a machine alone has the document %s, %v", raw, err)
	}
}
