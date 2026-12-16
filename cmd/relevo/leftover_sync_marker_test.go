package main

import (
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/store"
)

// TestALeftoverSyncMarkerChangesNothing covers a machine whose local file still
// says cloud sync is on. Nothing reads that mark: the machine's verbs answer, a
// gate is recorded, and an idle daemon leaves like any other.
func TestALeftoverSyncMarkerChangesNothing(t *testing.T) {
	root := verbHome(t)
	d, err := openDBDirect(machineDBPath())
	if err != nil {
		t.Fatalf("openDBDirect: %v", err)
	}
	if err := d.Local().KVPut("sync.enabled", []byte("true")); err != nil {
		t.Fatalf("KVPut: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	seedActorOverTwoCandidates(t)
	for _, args := range [][]string{{"status"}, {"gate", "claude/p/m", "--for", "1h"}} {
		if _, _, err := captureOutput(t, func() error { return run(args) }); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	out, _, err := captureOutput(t, func() error { return run([]string{"gate"}) })
	if err != nil || !strings.Contains(string(out), "claude") {
		t.Errorf("gates = %q, %v, want the one just recorded", out, err)
	}

	st := store.New(root)
	t.Cleanup(func() { _ = st.Close() })
	if a := daemonActivityNow(root, nil, st); !a.RootHeld || a.busy() {
		t.Errorf("activity = %+v, want idle with the root present", a)
	}
}
