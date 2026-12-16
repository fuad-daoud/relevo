package store

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// liveBinding returns a binding whose every overlay field carries a distinct
// non-zero value, so a strip that missed one would show.
func liveBinding() Binding {
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	b := newBinding("api", "/repo/a")
	b.Builder.StreamRound = 7
	b.Builder.StreamOffset = 9000
	b.Builder.StreamStart = 800
	b.Builder.StreamSegments = []StreamSegment{{Start: 800, Kind: "opencode"}}
	b.Builder.RemoteLive = &LiveFacts{At: now, PID: 4711, Tail: []string{"one", "two"}}
	b.Builder.RemoteStatus = "unreachable"
	b.RemoteUnreachableSince = now.Add(-time.Hour)
	viewed := now.Add(-30 * time.Second)
	b.ViewedAt = &viewed
	b.Serve = &ServeFacts{RepoID: "repo-1", BareRepo: "/srv/repo-1.git", LastSeen: now.Add(-2 * time.Hour)}
	b.Progress = &Progress{
		SampledAt:  now,
		Tree:       "treefp",
		TreeAt:     now.Add(-time.Minute),
		OutputAt:   now.Add(-2 * time.Second),
		ResumedAt:  now.Add(-3 * time.Minute),
		CPUTicks:   123,
		CPUTicksAt: now.Add(-time.Second),
	}
	return b
}

// strippedKeys are the keys that must never be in a binding's row.
var strippedKeys = []string{"stream_offset", "remote_live", "remote_status", "remote_unreachable_since", "sampled_at", "output_at", "cpu_ticks", "cpu_ticks_at", "last_seen"}

func assertNoStrippedKeys(t *testing.T, raw []byte, where string) {
	t.Helper()
	doc := string(raw)
	for _, key := range strippedKeys {
		if strings.Contains(doc, `"`+key+`"`) {
			t.Errorf("%s holds stripped key %q: %s", where, key, doc)
		}
	}
}

// TestLiveOverlaySplitMergeRoundTrip splits a binding and puts it together again: the
// row has no live key, what belongs with one stays in it, nothing of the binding is
// lost, and the caller's own is not touched.
func TestLiveOverlaySplitMergeRoundTrip(t *testing.T) {
	b, untouched := liveBinding(), liveBinding()
	doc, local, err := splitBinding(b)
	if err != nil {
		t.Fatalf("splitBinding: %v", err)
	}
	row := append(doc, local...)
	assertNoStrippedKeys(t, row, "the row")

	// What belongs with the live fields stays: the round the cursor is of, the
	// segments that render it, and the labels read from the row.
	for _, keep := range []string{`"stream_round"`, `"stream_start"`, `"stream_segments"`, `"tree"`, `"tree_at"`, `"resumed_at"`} {
		if !strings.Contains(string(row), keep) {
			t.Errorf("the row lost %s: %s", keep, row)
		}
	}
	if !reflect.DeepEqual(b, untouched) {
		t.Errorf("a split changed the caller's binding")
	}

	s := newStore(t)
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := s.Load("api")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := liveOf(b); !liveOf(got).same(want) {
		t.Errorf("a save and a load gave %+v, want %+v", liveOf(got), want)
	}
}

// TestSaveStripsLiveFieldsAndLoadMergesThem is the step-2 seam: Save then
// Load returns the full binding while the stored row holds none of
// the stripped keys (asserted on the raw JSON).
func TestSaveStripsLiveFieldsAndLoadMergesThem(t *testing.T) {
	s := newStore(t)
	if err := s.Save(liveBinding()); err != nil {
		t.Fatalf("Save: %v", err)
	}

	assertNoStrippedKeys(t, bindingDocs(t, s, "api"), "the row")

	got, err := s.Load("api")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := liveBinding()
	if got.Builder.StreamOffset != want.Builder.StreamOffset {
		t.Errorf("stream offset: got %d want %d", got.Builder.StreamOffset, want.Builder.StreamOffset)
	}
	if !reflect.DeepEqual(got.Builder.RemoteLive, want.Builder.RemoteLive) {
		t.Errorf("remote live: got %+v want %+v", got.Builder.RemoteLive, want.Builder.RemoteLive)
	}
	if got.Progress == nil || want.Progress == nil {
		t.Fatalf("progress object: got %v want %v", got.Progress, want.Progress)
	}
	if !got.Progress.SampledAt.Equal(want.Progress.SampledAt) ||
		!got.Progress.OutputAt.Equal(want.Progress.OutputAt) ||
		got.Progress.CPUTicks != want.Progress.CPUTicks ||
		!got.Progress.CPUTicksAt.Equal(want.Progress.CPUTicksAt) {
		t.Errorf("progress clocks: got %+v want %+v", got.Progress, want.Progress)
	}
	if got.Progress.Tree != want.Progress.Tree || !got.Progress.TreeAt.Equal(want.Progress.TreeAt) {
		t.Errorf("synced progress labels lost: got %+v", got.Progress)
	}
	if got.ViewedAt == nil || !got.ViewedAt.Equal(*want.ViewedAt) {
		t.Errorf("Load did not merge the viewed stamp: got %v want %v", got.ViewedAt, want.ViewedAt)
	}

	// List merges too (it reads the live documents another way).
	listed, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listed) != 1 || listed[0].Builder.StreamOffset != 9000 || listed[0].Builder.RemoteLive == nil {
		t.Errorf("List did not merge the overlay: %+v", listed)
	}
	if len(listed) == 1 && (listed[0].ViewedAt == nil || !listed[0].ViewedAt.Equal(*want.ViewedAt)) {
		t.Errorf("List did not merge the viewed stamp: got %v want %v", listed[0].ViewedAt, want.ViewedAt)
	}
}

// cursorTick advances only overlay fields and saves through the public API.
func cursorTick(t *testing.T, s *Store, offset int64) {
	t.Helper()
	b, err := s.Load("api")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	b.Builder.StreamOffset = offset
	b.Progress.SampledAt = b.Progress.SampledAt.Add(30 * time.Second)
	b.Progress.OutputAt = b.Progress.OutputAt.Add(30 * time.Second)
	if err := s.Save(b); err != nil {
		t.Fatalf("Save cursor %d: %v", offset, err)
	}
}

// TestOverlayTickWritesNoRecord pins the per-round cost the live document
// exists for: N saves that move only overlay fields write no
// binding row; one save that moves a field of the record writes exactly one.
func TestOverlayTickWritesNoRecord(t *testing.T) {
	s := newStore(t)
	if err := s.Save(liveBinding()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	writes := dbtest.CountWrites(t, s.StoresDir())

	for i, off := range []int64{1000, 2000, 3000, 4000, 5000} {
		cursorTick(t, s, off)
		if rows := writes.Rows(t, "binding"); len(rows) != 0 {
			t.Fatalf("cursor-only save %d wrote %d binding rows", i+1, len(rows))
		}
	}

	// The overlay holds the latest cursor and the next load resumes from it.
	got, err := s.Load("api")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Builder.StreamOffset != 5000 {
		t.Errorf("overlay cursor: got %d want 5000", got.Builder.StreamOffset)
	}

	// A real transition still writes exactly one shared row.
	before, err := s.Load("api")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	before.Halt = "needs a human"
	before.State = StateNeedsYou
	if err := s.Save(before); err != nil {
		t.Fatalf("Save transition: %v", err)
	}
	if rows := writes.Rows(t, "binding"); len(rows) != 1 {
		t.Fatalf("real transition wrote %d binding rows, want exactly 1", len(rows))
	}
	// ...and the overlay stayed current through it (case 2).
	got, err = s.Load("api")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Builder.StreamOffset != 5000 {
		t.Errorf("overlay after transition: got %d want 5000", got.Builder.StreamOffset)
	}
}

// TestConnectionFlipsWriteNoRecord pins the cost of a flaky link: one blip
// flips every served binding at once, so a flip must stay on this machine while
// the machine itself still reads the flip back.
func TestConnectionFlipsWriteNoRecord(t *testing.T) {
	s := newStore(t)
	if err := s.Save(newBinding("api", "/repo/a")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	writes := dbtest.CountWrites(t, s.StoresDir())
	since := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

	for _, step := range []struct {
		status string
		since  time.Time
	}{
		{"unreachable", since},
		{"idle", time.Time{}},
		{"running", time.Time{}},
		{"unreachable", since.Add(time.Minute)},
		{"", time.Time{}},
	} {
		b, err := s.Load("api")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		b.Builder.RemoteStatus = step.status
		b.RemoteUnreachableSince = step.since
		if err := s.Save(b); err != nil {
			t.Fatalf("Save %q: %v", step.status, err)
		}
		if rows := writes.Rows(t, "binding"); len(rows) != 0 {
			t.Fatalf("flip to %q wrote %d binding rows", step.status, len(rows))
		}
		got, err := s.Load("api")
		if err != nil {
			t.Fatalf("Load after %q: %v", step.status, err)
		}
		if got.Builder.RemoteStatus != step.status || !got.RemoteUnreachableSince.Equal(step.since) {
			t.Errorf("read back status %q since %v, want %q %v",
				got.Builder.RemoteStatus, got.RemoteUnreachableSince, step.status, step.since)
		}
		assertNoStrippedKeys(t, bindingDocs(t, s, "api"), "the row after a flip")
	}
}

// unchangedOnTheSharedRow asks the save's own gate whether b would skip the
// row a save of a wrote.
func unchangedOnTheSharedRow(t *testing.T, a, b Binding) bool {
	t.Helper()
	doc, local, err := splitBinding(a)
	if err != nil {
		t.Fatalf("splitBinding: %v", err)
	}
	st := stored{row: db.Binding{Doc: string(doc), LocalDoc: string(local)}}
	if a.Serve != nil {
		st.row.ServedClosed, st.row.ServedConfirmed = a.Serve.ClosedRound, a.Serve.AckedRound
	}
	return st.keeps(b)
}

// TestSyncedUnchangedIgnoresConnectionFields is what stops a reconcile
// rewriting the shared row for a flip that row never carries.
func TestSyncedUnchangedIgnoresConnectionFields(t *testing.T) {
	a := newBinding("api", "/repo/a")
	flipped := a
	flipped.Builder.RemoteStatus = "unreachable"
	if !unchangedOnTheSharedRow(t, a, flipped) {
		t.Error("a status flip reads as a synced change")
	}
	flipped = a
	flipped.RemoteUnreachableSince = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if !unchangedOnTheSharedRow(t, a, flipped) {
		t.Error("an outage stamp reads as a synced change")
	}
	moved := a
	moved.Round = a.Round + 1
	if unchangedOnTheSharedRow(t, a, moved) {
		t.Error("a round change reads as no synced change")
	}
}

// TestSyncedUnchangedSeesAConsultChange pins the slice changes the daemon must
// persist: an appended consult, and a consult moving running -> done.
func TestSyncedUnchangedSeesAConsultChange(t *testing.T) {
	base := newBinding("webshop", "/repo")
	withConsult := func(state ConsultState) Binding {
		b := base
		b.Consults = []Consult{{ID: "7f2a3c1d", Role: "reviewer", State: state}}
		return b
	}

	if !unchangedOnTheSharedRow(t, base, newBinding("webshop", "/repo")) {
		t.Fatal("two identically-built bindings read as a synced change")
	}
	if unchangedOnTheSharedRow(t, base, withConsult(ConsultRunning)) {
		t.Error("an appended consult reads as no synced change; the daemon would skip the save")
	}
	if unchangedOnTheSharedRow(t, withConsult(ConsultRunning), withConsult(ConsultDone)) {
		t.Error("running -> done reads as no synced change; the daemon would never persist the transition")
	}
}

// TestSyncedUnchangedIgnoresTheServeStamp pins that a poll stamp alone is not a
// synced change, so a save that moved only the overlay skips the shared row,
// while the server's own facts still count.
func TestSyncedUnchangedIgnoresTheServeStamp(t *testing.T) {
	a := newBinding("api", "/repo/a")
	a.Serve = &ServeFacts{RepoID: "repo-1", LastSeen: time.Date(2026, 11, 8, 20, 0, 0, 0, time.UTC)}
	b := newBinding("api", "/repo/a")
	b.Serve = &ServeFacts{RepoID: "repo-1", LastSeen: a.Serve.LastSeen.Add(time.Hour)}
	if !unchangedOnTheSharedRow(t, a, b) {
		t.Error("two bindings differing only in the serve stamp read as a synced change")
	}
	b.Serve.RepoID = "repo-2"
	if unchangedOnTheSharedRow(t, a, b) {
		t.Error("a changed serve repo read as no synced change")
	}
	for name, change := range map[string]func(*ServeFacts){
		"a closed round":    func(f *ServeFacts) { f.ClosedRound = 1 },
		"a confirmed round": func(f *ServeFacts) { f.AckedRound = 1 },
	} {
		b := newBinding("api", "/repo/a")
		b.Serve = &ServeFacts{RepoID: "repo-1"}
		change(b.Serve)
		if unchangedOnTheSharedRow(t, a, b) {
			t.Errorf("%s reads as no synced change; the server would never store it", name)
		}
	}
}

// TestServePollStampWritesNoRecord is the served-binding poll: the server
// stamps when a client last polled, at most hourly, on every polled binding. The
// stamp reads back, and no stamp writes a binding row.
func TestServePollStampWritesNoRecord(t *testing.T) {
	s := newStore(t)
	b := newBinding("api", "/repo/a")
	b.Serve = &ServeFacts{RepoID: "repo-1", BareRepo: "/srv/repo-1.git"}
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	writes := dbtest.CountWrites(t, s.StoresDir())
	seen := time.Date(2026, 11, 8, 20, 23, 5, 0, time.UTC)
	for i := range 3 {
		at := seen.Add(time.Duration(i) * time.Hour)
		fresh, err := s.Load("api")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		fresh.Serve.LastSeen = at
		if err := s.Save(fresh); err != nil {
			t.Fatalf("Save stamp %d: %v", i, err)
		}
		if rows := writes.Rows(t, "binding"); len(rows) != 0 {
			t.Fatalf("poll stamp %d wrote %d binding rows", i, len(rows))
		}
		got, err := s.Load("api")
		if err != nil {
			t.Fatalf("Load after stamp %d: %v", i, err)
		}
		if got.Serve == nil || !got.Serve.LastSeen.Equal(at) || got.Serve.RepoID != "repo-1" {
			t.Fatalf("after stamp %d serve facts = %+v, want LastSeen %v with the synced facts kept", i, got.Serve, at)
		}
	}
}

// TestSaveWithOverlayVerdict is the write-through gate flag: an overlay-only
// change persists locally and reports the shared row unchanged; a synced
// change reports it changed.
func TestSaveWithOverlayVerdict(t *testing.T) {
	s := newStore(t)
	if err := s.Save(liveBinding()); err != nil {
		t.Fatalf("Save: %v", err)
	}

	changed := func(mutate func(*Binding)) bool {
		t.Helper()
		b, err := s.Load("api")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		mutate(&b)
		var out bool
		if err := s.WithLock(func(tx *Tx) error {
			var err error
			out, err = tx.SaveWithOverlay(b)
			return err
		}); err != nil {
			t.Fatalf("SaveWithOverlay: %v", err)
		}
		return out
	}

	if changed(func(b *Binding) { b.Builder.StreamOffset = 6000 }) {
		t.Errorf("cursor-only save reported the shared row changed")
	}
	if got, err := s.Load("api"); err != nil || got.Builder.StreamOffset != 6000 {
		t.Errorf("cursor-only save did not persist the overlay: got %d err %v", got.Builder.StreamOffset, err)
	}
	if !changed(func(b *Binding) { b.Halt = "halted" }) {
		t.Errorf("synced-field save reported the shared row unchanged")
	}
}

// TestOverlayDeletedOnRemoveAndRebind pins case 5 across incarnations: a name
// deleted and re-added reads no stale cursor, and the dead row's key is gone.
func TestOverlayDeletedOnRemoveAndRebind(t *testing.T) {
	s := newStore(t)
	if err := s.Save(liveBinding()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	old := bindingRow(t, s, "api").ID
	if doc, err := testDB(t, s).LiveGet(old); err != nil || doc == "" {
		t.Fatalf("live document after the first save = %q, %v", doc, err)
	}

	if err := s.Delete("api"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if doc, err := testDB(t, s).LiveGet(old); err != nil || doc != "" {
		t.Errorf("delete left the live document %q (%v)", doc, err)
	}

	fresh := newBinding("api", "/repo/b")
	fresh.Builder.StreamRound = 1
	if err := s.Save(fresh); err != nil {
		t.Fatalf("rebind Save: %v", err)
	}
	got, err := s.Load("api")
	if err != nil {
		t.Fatalf("Load after rebind: %v", err)
	}
	if got.Builder.StreamOffset != 0 || got.Builder.RemoteLive != nil {
		t.Errorf("stale cursor leaked across incarnations: offset %d live %+v", got.Builder.StreamOffset, got.Builder.RemoteLive)
	}
}

// TestOverlayDeletedOnArchive drops the key on the archive path too.
func TestOverlayDeletedOnArchive(t *testing.T) {
	s := newStore(t)
	if err := s.Save(liveBinding()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	id := bindingRow(t, s, "api").ID
	if _, err := s.Archive("api"); err != nil {
		t.Fatalf("Archive: %v", err)
	}
	if doc, err := testDB(t, s).LiveGet(id); err != nil || doc != "" {
		t.Errorf("archive left the live document %q (%v)", doc, err)
	}
}

// TestSaveWithLogKeepsOverlayCurrent covers the save that brings entries: a
// save-with-log with advanced live fields leaves a stripped row and a current
// overlay.
func TestSaveWithLogKeepsOverlayCurrent(t *testing.T) {
	s := newStore(t)
	if err := s.Save(liveBinding()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	b, err := s.Load("api")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	b.Builder.StreamOffset = 11000
	err = s.WithLock(func(tx *Tx) error {
		return tx.SaveWithLog(b, LogEntry{TS: time.Now().UTC(), Round: 7, Direction: DirToBuilder, Kind: KindPrompt, Note: "go"})
	})
	if err != nil {
		t.Fatalf("SaveWithLog: %v", err)
	}
	assertNoStrippedKeys(t, bindingDocs(t, s, "api"), "the row after SaveWithLog")
	got, err := s.Load("api")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Builder.StreamOffset != 11000 {
		t.Errorf("SaveWithLog lost the cursor: got %d", got.Builder.StreamOffset)
	}
}

// failOn makes every write of one kind to a table of the shared file fail until the
// returned function is called: what a full disk or a killed process does to a save.
func failOn(t *testing.T, s *Store, op, table string) (heal func()) {
	t.Helper()
	raw := dbtest.RawOpen(t, db.SharedPath(s.StoresDir()))
	if _, err := raw.Exec(`CREATE TRIGGER broken BEFORE ` + op + ` ON ` + table + ` BEGIN SELECT RAISE(ABORT, 'broken'); END`); err != nil {
		t.Fatalf("break %s: %v", table, err)
	}
	return func() {
		if _, err := raw.Exec(`DROP TRIGGER broken`); err != nil {
			t.Fatalf("heal %s: %v", table, err)
		}
	}
}

// TestASaveThatDiedHalfwayReadsAsTheOldBinding pins the two files of one save: the live
// document is written first, and until the row follows, every read gives the old binding
// with its old live fields, whether it loads or lists. The next save then writes both.
func TestASaveThatDiedHalfwayReadsAsTheOldBinding(t *testing.T) {
	s := newStore(t)
	if err := s.Save(liveBinding()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	old, err := s.Load("api")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	next := old
	next.Round, next.Halt, next.Builder.StreamRound, next.Builder.StreamOffset = 8, "why", 8, 0

	heal := failOn(t, s, "UPDATE", "binding")
	for range 2 {
		if err := s.Save(next); err == nil {
			t.Fatal("a save whose row failed said nothing")
		}
	}
	heal()
	// A view that is stamped meanwhile is of the binding whichever row it has.
	viewed := time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC)
	if err := s.MarkViewed("api", viewed); err != nil {
		t.Fatalf("MarkViewed: %v", err)
	}
	old.ViewedAt = &viewed

	read := func(want Binding) {
		t.Helper()
		got, err := s.Load("api")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		want.UpdatedAt = got.UpdatedAt
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Load = %+v\nwant %+v", got, want)
		}
		list, err := s.List()
		if err != nil || len(list) != 1 || !reflect.DeepEqual(list[0], got) {
			t.Errorf("List = %+v, %v, want what Load gives", list, err)
		}
	}
	read(old)
	next.ViewedAt = nil
	if err := s.Save(next); err != nil {
		t.Fatalf("Save: %v", err)
	}
	next.ViewedAt = &viewed
	read(next)
}

// TestALostLiveDocumentCostsItsFieldsOnly pins a live document that is gone, or that a
// power cut took back to before the row it goes with: the binding reads without its live
// fields, and the next save gives it a document that fits.
func TestALostLiveDocumentCostsItsFieldsOnly(t *testing.T) {
	for name, lose := range map[string]func(old string) string{
		"gone":         func(string) string { return `{}` },
		"an older one": func(old string) string { return old },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			if err := s.Save(liveBinding()); err != nil {
				t.Fatalf("Save: %v", err)
			}
			d, id := testDB(t, s), bindingRow(t, s, "api").ID
			older, err := d.LiveGet(id)
			if err != nil {
				t.Fatalf("LiveGet: %v", err)
			}
			b, err := s.Load("api")
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			b.Halt, b.Builder.StreamOffset = "why", 9100
			if err := s.Save(b); err != nil {
				t.Fatalf("Save: %v", err)
			}
			if err := d.LiveUpdate(id, func(string) (string, error) { return lose(older), nil }); err != nil {
				t.Fatalf("LiveUpdate: %v", err)
			}

			got, err := s.Load("api")
			if err != nil || got.Halt != "why" {
				t.Fatalf("Load = %q, %v, want the row as it was saved", got.Halt, err)
			}
			if list, err := s.List(); err != nil || len(list) != 1 || list[0].Halt != "why" {
				t.Fatalf("List = %+v, %v, want the binding", list, err)
			}
			lost, err := d.LiveGet(id)
			if err != nil {
				t.Fatalf("LiveGet: %v", err)
			}
			for saved, change := range map[string]func(*Binding){
				"the cursor too": func(b *Binding) { b.Builder.StreamOffset = 9200 },
				"the row alone":  func(b *Binding) { b.Halt += "!" },
				"nothing":        func(*Binding) {},
			} {
				if err := d.LiveUpdate(id, func(string) (string, error) { return lost, nil }); err != nil {
					t.Fatalf("LiveUpdate: %v", err)
				}
				next, err := s.Load("api")
				if err != nil {
					t.Fatalf("Load: %v", err)
				}
				change(&next)
				if err := s.Save(next); err != nil {
					t.Fatalf("Save: %v", err)
				}
				if again, err := s.Load("api"); err != nil || again.Builder.StreamOffset != next.Builder.StreamOffset || again.Halt != next.Halt {
					t.Errorf("after a save of %s: cursor %d, halt %q, %v, want %d and %q",
						saved, again.Builder.StreamOffset, again.Halt, err, next.Builder.StreamOffset, next.Halt)
				}
				if st, err := s.live(d, "api"); err != nil || st.lost {
					t.Errorf("after a save of %s the document still does not fit: %+v, %v", saved, st, err)
				}
			}
		})
	}
}

// TestAReadBetweenSavesGivesOneState pins a reader that has the row when two more saves
// go through: the live document no longer holds what went with that row, and the reader
// asks for both again instead of giving the round of one save with the cursor of another.
func TestAReadBetweenSavesGivesOneState(t *testing.T) {
	const first, last = 7, 9
	setup := func(t *testing.T) (s *Store, saveTwice func()) {
		s = newStore(t)
		b := liveBinding()
		b.Round, b.Builder.StreamOffset = first, first*1000
		b = save(t, s, b)
		// A binding after it that fits must not stand in for the one that does not.
		other := liveBinding()
		other.Name, other.CWD = "zoo", "/repo/z"
		save(t, s, other)
		return s, func() {
			for b.Round < last {
				b.Round++
				b.Builder.StreamOffset = int64(b.Round) * 1000
				save(t, s, b)
			}
		}
	}
	check := func(t *testing.T, got Binding) {
		t.Helper()
		if got.Round != last || got.Builder.StreamOffset != last*1000 {
			t.Errorf("round %d with the cursor %d, want %d with %d", got.Round, got.Builder.StreamOffset, last, last*1000)
		}
	}

	t.Run("one", func(t *testing.T) {
		s, saveTwice := setup(t)
		d := testDB(t, s)
		st, err := liveFrom(d, "api", func() (db.Binding, bool, error) {
			row, ok, err := d.LiveBinding("", "api")
			saveTwice()
			return row, ok, err
		})
		if err != nil || st == nil || st.lost {
			t.Fatalf("liveFrom = %+v, %v, want the binding with its live fields", st, err)
		}
		check(t, st.b)
	})
	t.Run("list", func(t *testing.T) {
		s, saveTwice := setup(t)
		list, err := s.listLive(func(d *db.DB) ([]db.Binding, error) {
			rows, err := d.LiveBindings("")
			saveTwice()
			return rows, err
		})
		if err != nil || len(list) != 2 {
			t.Fatalf("listLive = %+v, %v, want two", list, err)
		}
		check(t, list[0])
	})
}

// TestAViewStampedDuringASaveIsKept pins the view of a reader that looked at the binding
// between a save's read of it and its write of the live document. A reader takes no lock,
// so only the document itself can tell the save, in both of the versions it holds.
func TestAViewStampedDuringASaveIsKept(t *testing.T) {
	for _, changes := range []bool{false, true} {
		s := newStore(t)
		if err := s.Save(liveBinding()); err != nil {
			t.Fatalf("Save: %v", err)
		}
		d := testDB(t, s)
		cur, err := s.live(d, "api")
		if err != nil || cur == nil {
			t.Fatalf("live: %v, %v", cur, err)
		}
		later := cur.live.ViewedAt.Add(time.Hour)
		if err := putViewed(d, cur.row.ID, "api", later); err != nil {
			t.Fatalf("putViewed: %v", err)
		}

		next := cur.b
		next.Builder.StreamOffset++
		version, err := putLive(d, cur.row.ID, cur, next, changes)
		if err != nil {
			t.Fatalf("putLive: %v", err)
		}
		raw, err := d.LiveGet(cur.row.ID)
		if err != nil {
			t.Fatalf("LiveGet: %v", err)
		}
		for _, v := range []uint64{cur.version, version} {
			if got, ok := liveAt(raw, v, "api"); !ok || !got.ViewedAt.Equal(later) {
				t.Errorf("changes %v: version %d was viewed %s (%v), want %s", changes, v, got.ViewedAt, ok, later)
			}
		}
		if got, _ := liveAt(raw, version, "api"); got.StreamOffset != next.Builder.StreamOffset {
			t.Errorf("changes %v: offset = %d, want the saved %d", changes, got.StreamOffset, next.Builder.StreamOffset)
		}
	}
}
