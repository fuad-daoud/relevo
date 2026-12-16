package config

import (
	"testing"
)

// TestLocalMigrationMarkerIsIdempotent pins that the local-layer marker ends the
// move of a database whose shared bodies still carry a machine field: the second
// run must report no move and change neither the shared bodies nor the local
// overrides -- the marker, not the state of the bodies, is what makes a repeat a
// no-op.
func TestLocalMigrationMarkerIsIdempotent(t *testing.T) {
	t.Parallel()

	s := openStore(t)
	seedSharedDoc(t, s, map[Section]string{
		Candidates: docCandidates,
		Accounts:   `[{"name":"work","harness":"claude","groups":["anthropic"],"config_dir":"/legacy/dir"}]`,
	})
	// The marker is not set: this is the state of a machine whose move never ran.
	if err := s.db.KVDelete(localLayerMarker); err != nil {
		t.Fatalf("clear the local layer marker: %v", err)
	}

	// The first run is the move.
	if moved, err := s.EnsureLocalLayer(); err != nil || !moved {
		t.Fatalf("EnsureLocalLayer = %v, %v; want the machine fields moved", moved, err)
	}
	if _, ok, err := s.db.KVGet(localLayerMarker); err != nil || !ok {
		t.Fatalf("the %q marker = %v, %v; want the move recorded", localLayerMarker, ok, err)
	}

	before := snapshotLocalMove(t, s)

	// The second run is the idempotence: it reports no move, and neither the
	// shared bodies nor the local overrides move under it.
	if moved, err := s.EnsureLocalLayer(); err != nil || moved {
		t.Fatalf("EnsureLocalLayer again = %v, %v; want the marker to make it a no-op", moved, err)
	}

	after := snapshotLocalMove(t, s)
	if len(after) != len(before) {
		t.Errorf("the second run changed what is stored: %d entries became %d", len(before), len(after))
	}
	for key, was := range before {
		now := after[key]
		if was[0] == "" && was[1] == now[1] {
			continue
		}
		if was[1] == "" && was[0] == now[0] {
			continue
		}
		if !sameJSON([]byte(was[0]), []byte(now[0])) {
			t.Errorf("the second run changed the shared body behind %q:\n%s\n%s", key, was[0], now[0])
		}
		if !sameJSON([]byte(was[1]), []byte(now[1])) {
			t.Errorf("the second run changed the local override for %q:\n%s\n%s", key, was[1], now[1])
		}
	}

	// A third run is still a no-op, so a binding that calls the step on every
	// open costs one kv read and no write.
	if moved, err := s.EnsureLocalLayer(); err != nil || moved {
		t.Fatalf("EnsureLocalLayer a third time = %v, %v; want a no-op", moved, err)
	}
}

// snapshotLocalMove is the state the move acts on: the shared body of every
// section it can rewrite, and every local override, each keyed by what it
// is stored under.
func snapshotLocalMove(t *testing.T, s *Store) map[string][2]string {
	t.Helper()
	local := s.db.LocalOrSelf()
	out := map[string][2]string{}
	for _, sec := range []Section{Accounts, Policy} {
		shared, _, err := local.ConfigGet(string(sec))
		if err != nil {
			t.Fatalf("read the shared %s body: %v", sec, err)
		}
		out["shared/"+string(sec)] = [2]string{string(shared), ""}
	}
	keys, err := local.ConfigLocalKeys("")
	if err != nil {
		t.Fatalf("list the local overrides: %v", err)
	}
	if len(keys) == 0 {
		t.Fatalf("the move left no local override, so there is nothing to hold still")
	}
	for _, key := range keys {
		patch, _, err := local.ConfigLocalGet(key)
		if err != nil {
			t.Fatalf("read the local override for %q: %v", key, err)
		}
		out["local/"+key] = [2]string{"", string(patch)}
	}
	return out
}
