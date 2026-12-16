package store

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

func newBinding(name, cwd string) Binding {
	return Binding{
		Name:             name,
		CWD:              cwd,
		MasterMind:       Endpoint{PaneID: "w2:p3", SessionID: "abc", Kind: "claude"},
		Builder:          Endpoint{AgentName: name + "-builder", PaneID: "w2:p4", Kind: "opencode"},
		BuilderCandidate: "builder",
		Round:            1,
		State:            StateActive,
		RoundCap:         20,
		RoundTimeoutMS:   1800000,
	}
}

func testDB(t *testing.T, s *Store) *db.DB {
	t.Helper()
	d, err := s.DB()
	if err != nil {
		t.Fatalf("DB: %v", err)
	}
	return d
}

// bindingRow returns the row a saved binding is stored as.
func bindingRow(t *testing.T, s *Store, name string) db.Binding {
	t.Helper()
	row, ok, err := testDB(t, s).LiveBinding(s.owner, name)
	if err != nil || !ok {
		t.Fatalf("LiveBinding(%q): ok=%v err=%v", name, ok, err)
	}
	return row
}

// bindingDocs returns the two documents of a saved binding, one after the other.
func bindingDocs(t *testing.T, s *Store, name string) []byte {
	t.Helper()
	row := bindingRow(t, s, name)
	return []byte(row.Doc + row.LocalDoc)
}

// holdStateLock takes the store's state lock and keeps it held until the
// returned release runs, so a caller can prove a read does not wait on it.
func holdStateLock(t *testing.T, s *Store) (release func()) {
	t.Helper()
	holding := make(chan struct{})
	unblock := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- s.WithLock(func(tx *Tx) error {
			close(holding)
			<-unblock
			return nil
		})
	}()
	<-holding
	return func() {
		close(unblock)
		if err := <-holderDone; err != nil {
			t.Errorf("WithLock holder: %v", err)
		}
	}
}

// bindingEvents returns the stored events of name, so a test can assert on what an
// entry says and on what its columns do.
func bindingEvents(t *testing.T, s *Store, name string) []db.Event {
	t.Helper()
	evs, err := testDB(t, s).Events(bindingRow(t, s, name).ID, 0)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	return evs
}

func seedBinding(t *testing.T) (*Store, string) {
	t.Helper()
	s := newStore(t)
	if err := s.Save(newBinding("webshop", "/repo")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	return s, "webshop"
}

func withBinding(b Binding, mutate func(*Binding)) Binding {
	mutate(&b)
	return b
}

// putDoc puts name's live row with raw document JSON, so a test can seed a shape the
// store's own writers would not produce. What of it is local goes to the local half.
func putDoc(t *testing.T, s *Store, name, doc string) {
	t.Helper()
	d := testDB(t, s)
	row, ok, err := d.LiveBinding(s.owner, name)
	if err != nil {
		t.Fatalf("LiveBinding(%q): %v", name, err)
	}
	if !ok {
		row = db.Binding{ID: db.NewID(), Owner: s.owner, Name: name, State: "active", Round: 1, CreatedAt: time.Now()}
	}
	var b Binding
	if err := json.Unmarshal([]byte(doc), &b); err != nil {
		t.Fatalf("decode %s: %v", doc, err)
	}
	_, local, err := splitBinding(b)
	if err != nil {
		t.Fatalf("splitBinding: %v", err)
	}
	row.Doc, row.LocalDoc = doc, string(local)
	if err := d.Tx(func(tx *db.Tx) error { return tx.BindingSave(db.BindingWrite{Binding: row}) }); err != nil {
		t.Fatalf("BindingSave(%q): %v", name, err)
	}
}

// putEventJSON replaces name's events with raw entry JSON, so a test can seed a
// log the store's own writers would not produce.
func putEventJSON(t *testing.T, s *Store, name string, lines []string) {
	t.Helper()
	d := testDB(t, s)
	id := bindingRow(t, s, name).ID
	if _, err := dbtest.RawOpen(t, db.SharedPath(s.StoresDir())).Exec(`DELETE FROM event WHERE binding_id = ?`, id); err != nil {
		t.Fatalf("delete events of %q: %v", name, err)
	}
	evs := make([]db.Event, 0, len(lines))
	for i, line := range lines {
		evs = append(evs, db.Event{Seq: i + 1, Entry: line})
	}
	if err := d.Tx(func(tx *db.Tx) error {
		return tx.BindingSave(db.BindingWrite{Binding: db.Binding{ID: id}, Events: evs})
	}); err != nil {
		t.Fatalf("events of %q: %v", name, err)
	}
}

func containsAll(haystack []string, names map[string][]byte) bool {
	have := map[string]bool{}
	for _, h := range haystack {
		have[h] = true
	}
	for name := range names {
		if !have[name] {
			return false
		}
	}
	return true
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
