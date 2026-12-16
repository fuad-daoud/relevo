package availability

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// localGates is a runtime whose ledger is a real machine-local file, which is the
// only place a gate write is stamped.
func localGates(t *testing.T) (Deps, *db.DB) {
	t.Helper()
	local, err := db.Open(filepath.Join(t.TempDir(), "relevo.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = local.Close() })
	d := testDeps(t)
	d.Gates, d.Local = local, local
	return d, local
}

// gateStamp is the stamp of one subject's last write here, 0 when it has none.
func gateStamp(t *testing.T, local *db.DB, subject string) hlc.Stamp {
	t.Helper()
	text, ok, err := local.ConfigWriteStamp("gates/" + subject)
	if err != nil {
		t.Fatalf("ConfigWriteStamp(%s): %v", subject, err)
	}
	if !ok {
		return 0
	}
	stamp, err := hlc.ParseStamp(text)
	if err != nil {
		t.Fatalf("ParseStamp(%q): %v", text, err)
	}
	return stamp
}

// TestAPersonsGateEditIsStamped pins both directions of a gate edit: recording a
// limit stamps its subject and no other, and clearing it stamps it again, later, so
// the clear wins over the limit it lifted wherever the two meet. A clear that finds
// no gate stamps nothing, or it would beat another machine's real limit.
func TestAPersonsGateEditIsStamped(t *testing.T) {
	t.Parallel()
	d, local := localGates(t)

	if _, err := Unavailable(d, "test", baseTime.Add(time.Hour), "quota"); err != nil {
		t.Fatalf("Unavailable: %v", err)
	}
	set := gateStamp(t, local, "test")
	if set == 0 {
		t.Fatal("recording a limit left its subject unstamped")
	}
	if got := gateStamp(t, local, "other"); got != 0 {
		t.Errorf("an untouched subject is stamped %d", got)
	}

	if _, removed, err := Available(d, "test", ClearedByMasterMind); err != nil || removed == 0 {
		t.Fatalf("Available = (%d, %v), want the gate lifted", removed, err)
	}
	cleared := gateStamp(t, local, "test")
	if cleared <= set {
		t.Errorf("the clear is stamped %d, want it later than the limit's %d", cleared, set)
	}

	if _, removed, err := Available(d, "test", ClearedByMasterMind); err != nil || removed != 0 {
		t.Fatalf("second Available = (%d, %v), want nothing left to lift", removed, err)
	}
	if got := gateStamp(t, local, "test"); got != cleared {
		t.Errorf("a clear that lifted nothing moved the stamp from %d to %d", cleared, got)
	}
}

// TestASpawnFailureIsUnstamped pins that a write which is not a person's edit of a
// gate changes the ledger and no stamp: a spawn failure says only that this machine
// could not start a candidate.
func TestASpawnFailureIsUnstamped(t *testing.T) {
	t.Parallel()
	d, local := localGates(t)

	RecordSpawnFailure(d, testAgyRef, "webshop", fmt.Errorf("boom"))

	l, err := LoadLedger(local)
	if err != nil {
		t.Fatalf("LoadLedger: %v", err)
	}
	if len(l.Entries) != 1 || l.Entries[0].Subject != testAgyRef {
		t.Fatalf("ledger = %+v, want the spawn failure recorded", l.Entries)
	}
	if got := gateStamp(t, local, testAgyRef); got != 0 {
		t.Errorf("a spawn failure was stamped %d", got)
	}
}

// TestALedgerThatIsNotTheLocalFileIsUnstamped pins that a gate written to another
// ledger, the way a server records its own, leaves this machine's stamps alone.
func TestALedgerThatIsNotTheLocalFileIsUnstamped(t *testing.T) {
	t.Parallel()
	d, local := localGates(t)
	d.Gates = testDeps(t).Gates

	if _, err := Unavailable(d, "test", baseTime.Add(time.Hour), "quota"); err != nil {
		t.Fatalf("Unavailable: %v", err)
	}
	if got := gateStamp(t, local, "test"); got != 0 {
		t.Errorf("a gate in another ledger was stamped %d on this machine", got)
	}
}

// TestNoConfigSectionIsAStampPrefix pins that gates, repository answers and config
// items can share one stamp table: no config section has the name the others start
// their keys with, so neither can be read back as the other.
func TestNoConfigSectionIsAStampPrefix(t *testing.T) {
	t.Parallel()
	for _, prefix := range []string{gateStampPrefix, "consent/"} {
		for _, sec := range config.Sections {
			if strings.HasPrefix(string(sec)+"/", prefix) {
				t.Errorf("the config section %q meets the stamp prefix %q", sec, prefix)
			}
		}
	}
}
