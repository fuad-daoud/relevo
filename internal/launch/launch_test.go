package launch_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/launch"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

const name = "webshop"

var now = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

// fakeRunner starts nothing. It finds what it started by the token.
type fakeRunner struct {
	spawn.Runner // the methods no start needs

	startErr error
	findErr  error
	killErr  error
	onStart  func(spawn.ProcSpec)

	procs  []spawn.ProcSpec
	ended  map[int]bool
	killed []int
	asked  int
}

func (f *fakeRunner) handle(i int) spawn.ProcHandle {
	return spawn.ProcHandle{PID: 4001 + i, StartedAt: now.Add(time.Duration(i) * time.Second)}
}

func (f *fakeRunner) Start(_ context.Context, spec spawn.ProcSpec) (spawn.ProcHandle, error) {
	if f.startErr != nil {
		return spawn.ProcHandle{}, f.startErr
	}
	f.procs = append(f.procs, spec)
	if f.onStart != nil {
		f.onStart(spec)
	}
	return f.handle(len(f.procs) - 1), nil
}

func (f *fakeRunner) Alive(_ context.Context, h spawn.ProcHandle) (bool, error) {
	return !f.ended[h.PID], f.findErr
}

func (f *fakeRunner) Kill(_ context.Context, h spawn.ProcHandle, _ string) error {
	if f.killErr != nil {
		return f.killErr
	}
	f.killed = append(f.killed, h.PID)
	return nil
}

func (f *fakeRunner) Site() string { return "here" }

func (f *fakeRunner) FindByToken(_ context.Context, q spawn.TokenQuery) (spawn.ProcHandle, bool, error) {
	f.asked++
	if f.findErr != nil {
		return spawn.ProcHandle{}, false, f.findErr
	}
	for i, p := range f.procs {
		if p.Token == q.Token && !f.ended[f.handle(i).PID] {
			return f.handle(i), true, nil
		}
	}
	return spawn.ProcHandle{}, false, nil
}

// world is one store with a binding between two rounds, and the runner of its starts.
type world struct {
	st     *store.Store
	runner *fakeRunner
	clock  time.Time
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{st: storetest.New(t), runner: &fakeRunner{ended: map[int]bool{}}, clock: now}
	if err := w.st.Save(store.Binding{Name: name, CWD: t.TempDir(), State: store.StateActive, Round: 1}); err != nil {
		t.Fatal(err)
	}
	launch.SettleWith(w.st, w.runner, func() time.Time { return w.clock })
	return w
}

func (w *world) load(t *testing.T) store.Binding {
	t.Helper()
	b, err := w.st.Load(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (w *world) rows(t *testing.T) []db.Runner {
	t.Helper()
	d, err := w.st.DB()
	if err != nil {
		t.Fatal(err)
	}
	row, ok, err := d.LiveBinding("", name)
	if err != nil || !ok {
		t.Fatalf("LiveBinding = %t, %v", ok, err)
	}
	rows, err := d.RunnersOf(row.ID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// intent is round 2 as the caller would save it.
func (w *world) intent(t *testing.T) (spawn.ProcSpec, launch.Intent) {
	t.Helper()
	b := w.load(t)
	b.Round, b.RoundStartedAt = 2, now
	b.Builder = store.Endpoint{Mode: store.ModeHeadless, LogPath: w.st.StreamPath(name, 2)}
	spec := spawn.ProcSpec{Argv: []string{"true"}, StreamPath: w.st.StreamPath(name, 2), Scope: &spawn.ScopeSpec{Unit: "relevo-round-x"}}
	return spec, launch.Intent{Part: store.PartRound, Binding: b, Entries: []store.LogEntry{{
		TS: now, Round: 2, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true,
	}}}
}

func (w *world) start(t *testing.T, tx *store.Tx) (spawn.ProcHandle, error) {
	t.Helper()
	spec, in := w.intent(t)
	return launch.Starter{Runner: w.runner, Now: func() time.Time { return w.clock }, Tx: tx}.Start(t.Context(), spec, in)
}

// abandon starts round 2 and saves nothing, as a relevo that died right after.
func (w *world) abandon(t *testing.T) spawn.ProcHandle {
	t.Helper()
	var h spawn.ProcHandle
	if err := w.st.WithLock(func(tx *store.Tx) error {
		var err error
		h, err = w.start(t, tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return h
}

// abandonUnnamed is abandon for one that died before it knew the pid.
func (w *world) abandonUnnamed(t *testing.T) {
	t.Helper()
	w.runner.onStart = func(spawn.ProcSpec) { panic("the relevo dies here") }
	defer func() { w.runner.onStart = nil }()
	func() {
		defer func() { _ = recover() }()
		w.abandon(t)
	}()
	if rows := w.rows(t); len(rows) != 1 || rows[0].Running {
		t.Fatalf("rows = %d, want the one that is starting", len(rows))
	}
}

func (w *world) settle(t *testing.T) {
	t.Helper()
	if err := w.st.SettleRunners(); err != nil {
		t.Fatalf("SettleRunners: %v", err)
	}
}

func (w *world) wantRound(t *testing.T, round, pid, entries int) {
	t.Helper()
	b := w.load(t)
	if b.Round != round || b.Builder.PID != pid {
		t.Errorf("binding = round %d with pid %d, want round %d with pid %d", b.Round, b.Builder.PID, round, pid)
	}
	log, err := w.st.ReadLog(name)
	if err != nil {
		t.Fatal(err)
	}
	if len(log) != entries {
		t.Errorf("log = %d entries, want %d", len(log), entries)
	}
}

func TestAStartIsRecordedBeforeItsProcess(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	var during []db.Runner
	w.runner.onStart = func(spawn.ProcSpec) { during = w.rows(t) }
	h := w.abandon(t)

	if len(during) != 1 || during[0].Running || during[0].PID != 0 {
		t.Fatalf("rows while the process starts = %+v, want one that is starting", during)
	}
	spec := w.runner.procs[0]
	if spec.Token == "" || during[0].Token != string(spec.Token) || during[0].Unit != "relevo-round-x" || during[0].Site != "here" {
		t.Error("the row does not name the token, the unit and the site the process got")
	}
	after := w.rows(t)
	if len(after) != 1 || !after[0].Running || after[0].PID != h.PID || after[0].StartedAt != h.StartedAt.Unix() {
		t.Errorf("rows after the start = %+v, want the process %d running", after, h.PID)
	}
}

func TestASavedStartIsSettledByItsSave(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	if err := w.st.WithLock(func(tx *store.Tx) error {
		h, err := w.start(t, tx)
		if err != nil {
			return err
		}
		_, in := w.intent(t)
		in.Binding.Builder.PID, in.Binding.Builder.StartedAt = h.PID, h.StartedAt.Unix()
		return tx.SaveWithLog(in.Binding, in.Entries...)
	}); err != nil {
		t.Fatal(err)
	}
	if rows := w.rows(t); len(rows) != 1 || rows[0].Intent != "" {
		t.Errorf("rows = %+v, want one without an intent", rows)
	}
	w.settle(t)
	w.wantRound(t, 2, 4001, 1)
	if w.runner.asked != 0 {
		t.Errorf("a start that was saved was looked for %d times", w.runner.asked)
	}

	b := w.load(t)
	b.Builder.PID, b.Builder.StartedAt = 0, 0
	if err := w.st.Save(b); err != nil {
		t.Fatal(err)
	}
	if rows := w.rows(t); len(rows) != 0 {
		t.Errorf("rows of a process the binding no longer names = %+v", rows)
	}
}

func TestAFailedStartLeavesNoRecord(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.runner.startErr = errors.New("no such binary")
	err := w.st.WithLock(func(tx *store.Tx) error { _, err := w.start(t, tx); return err })
	if !errors.Is(err, w.runner.startErr) || errors.Is(err, launch.ErrNotRecorded) {
		t.Errorf("Start = %v, want the runner's own error", err)
	}
	if rows := w.rows(t); len(rows) != 0 {
		t.Errorf("rows = %+v, want none", rows)
	}
}

func TestAStartThatCannotBeRecordedStartsNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.refuse(t, "INSERT")
	err := w.st.WithLock(func(tx *store.Tx) error { _, err := w.start(t, tx); return err })
	if !errors.Is(err, launch.ErrNotRecorded) || len(w.runner.procs) != 0 {
		t.Errorf("Start = %v with %d processes, want it refused", err, len(w.runner.procs))
	}
}

// refuse makes the private file refuse an operation on runner rows.
func (w *world) refuse(t *testing.T, op string) {
	t.Helper()
	trigger := `CREATE TRIGGER refuse BEFORE ` + op + ` ON runner BEGIN SELECT RAISE(ABORT, 'refused'); END`
	if _, err := dbtest.RawOpen(t, db.PrivatePath(w.st.StoresDir())).Exec(trigger); err != nil {
		t.Fatal(err)
	}
}

// TestAPidThatCannotBeRecordedDoesNotFailTheStart covers the moment when the process is
// there already: its token is recorded, so it is found by that.
func TestAPidThatCannotBeRecordedDoesNotFailTheStart(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.refuse(t, "UPDATE")
	if h := w.abandon(t); h.PID != 4001 {
		t.Fatalf("handle = %+v", h)
	}
	if rows := w.rows(t); len(rows) != 1 || rows[0].Running {
		t.Errorf("rows = %+v, want the one that is starting", rows)
	}
	w.settle(t)
	w.wantRound(t, 2, 4001, 1)
}

func TestAnAbandonedStartIsSavedByTheNext(t *testing.T) {
	t.Parallel()
	for what, abandon := range map[string]func(*world, *testing.T){
		"before its pid is recorded": (*world).abandonUnnamed,
		"after its pid is recorded":  func(w *world, t *testing.T) { w.abandon(t) },
	} {
		t.Run(what, func(t *testing.T) {
			w := newWorld(t)
			abandon(w, t)
			w.wantRound(t, 1, 0, 0)
			w.settle(t)
			w.wantRound(t, 2, 4001, 1)
			w.settle(t)
			w.wantRound(t, 2, 4001, 1)
			if len(w.runner.killed) != 0 || len(w.runner.procs) != 1 {
				t.Errorf("killed %v of %d processes, want the one left alone", w.runner.killed, len(w.runner.procs))
			}
		})
	}
}

// TestAStartThatEndedIsSavedAsEnded covers a process that was over before anybody saved
// it: what it left has to reach the round.
func TestAStartThatEndedIsSavedAsEnded(t *testing.T) {
	t.Parallel()
	write := func(path string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Error(err)
		}
	}
	for what, left := range map[string]func(*store.Store) string{
		"output": func(s *store.Store) string { return s.StreamPath(name, 2) },
		"report": func(s *store.Store) string { return s.ReportPath(name, 2) },
		"marker": func(s *store.Store) string { return s.DonePath(name, 2) },
	} {
		t.Run(what, func(t *testing.T) {
			w := newWorld(t)
			w.abandonUnnamed(t)
			w.runner.ended[4001] = true
			write(left(w.st))
			w.settle(t)
			w.wantRound(t, 2, spawn.EndedPID, 1)
		})
	}
	t.Run("its pid was recorded", func(t *testing.T) {
		w := newWorld(t)
		w.abandon(t)
		w.runner.ended[4001] = true
		w.settle(t)
		w.wantRound(t, 2, 4001, 1)
	})
	t.Run("output from before the start is none of it", func(t *testing.T) {
		w := newWorld(t)
		write(w.st.StreamPath(name, 2))
		w.abandonUnnamed(t)
		w.runner.ended[4001] = true
		w.settle(t)
		w.wantRound(t, 1, 0, 0)
	})
}

func TestAStartNobodyCanTellAboutStays(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.abandonUnnamed(t)
	w.runner.findErr = spawn.ErrRunnerUnknown

	unsettled := func() (found *store.Runner) {
		t.Helper()
		if err := w.st.WithLock(func(tx *store.Tx) error {
			found = tx.Unsettled(name)
			if other := tx.Unsettled("other"); other != nil {
				t.Errorf("Unsettled(other) = round %d", other.Round)
			}
			_, err := w.start(t, tx)
			if !errors.Is(err, launch.ErrNotRecorded) || !errors.Is(err, db.ErrRunnerOpen) {
				t.Errorf("a second start = %v, want it refused", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return found
	}
	if r := unsettled(); r == nil || r.Round != 2 || r.Part != store.PartRound {
		t.Fatalf("Unsettled = %v, want round 2", r)
	}
	unsettled()
	if w.runner.asked != 1 {
		t.Errorf("asked %d times within a moment, want 1", w.runner.asked)
	}
	w.wantRound(t, 1, 0, 0)

	w.clock = w.clock.Add(time.Minute)
	w.runner.findErr = nil
	w.settle(t)
	w.wantRound(t, 2, 4001, 1)
	if len(w.runner.procs) != 1 {
		t.Errorf("%d processes were started, want 1", len(w.runner.procs))
	}
}

// TestAnOutdatedStartIsStopped covers a binding somebody changed past the start. Its
// process belongs to no round, so it must not go on.
func TestAnOutdatedStartIsStopped(t *testing.T) {
	t.Parallel()
	for what, change := range map[string]func(*testing.T, *world, *store.Store){
		"the binding is gone": func(t *testing.T, _ *world, s *store.Store) {
			if err := s.Delete(name); err != nil {
				t.Fatal(err)
			}
		},
		"the binding is done": func(t *testing.T, w *world, s *store.Store) {
			b := w.load(t)
			b.State = store.StateDone
			if err := s.Save(b); err != nil {
				t.Fatal(err)
			}
		},
		"the round has moved on": func(t *testing.T, w *world, s *store.Store) {
			b := w.load(t)
			b.Round = 5
			if err := s.Save(b); err != nil {
				t.Fatal(err)
			}
		},
		"the binding names another process": func(t *testing.T, w *world, s *store.Store) {
			b := w.load(t)
			b.Builder.PID, b.Builder.StartedAt = 99, 99
			if err := s.Save(b); err != nil {
				t.Fatal(err)
			}
		},
	} {
		for _, running := range []bool{true, false} {
			w := newWorld(t)
			w.abandon(t)
			w.runner.ended[4001] = !running
			// A store without a settler, as a relevo from before this one has.
			change(t, w, storetest.At(t, w.st.Root()))
			w.settle(t)

			want := []int{4001}
			if !running {
				want = nil
			}
			if !reflect.DeepEqual(w.runner.killed, want) {
				t.Errorf("%s, running %t: killed %v, want %v", what, running, w.runner.killed, want)
			}
			d, err := w.st.DB()
			if err != nil {
				t.Fatal(err)
			}
			open, err := d.RunnersOpen("")
			if err != nil || len(open) != 0 {
				t.Errorf("%s: open rows = %d, %v", what, len(open), err)
			}
		}
	}
}

// TestAnUnknownStartWithoutABindingIsGivenUp: a human unbound it after being told, so
// nothing is left that would ever use the answer.
func TestAnUnknownStartWithoutABindingIsGivenUp(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.abandonUnnamed(t)
	if err := storetest.At(t, w.st.Root()).Delete(name); err != nil {
		t.Fatal(err)
	}
	open := func() int {
		d, err := w.st.DB()
		if err != nil {
			t.Fatal(err)
		}
		rows, err := d.RunnersOpen("")
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}

	// A relevo that has no runner cannot give up for one that has.
	launch.SettleWith(w.st, nil, nil)
	w.settle(t)
	if open() != 1 {
		t.Fatal("a store without a runner dropped the start")
	}
	w.runner.findErr = spawn.ErrRunnerUnknown
	launch.SettleWith(w.st, w.runner, nil)
	w.settle(t)
	if open() != 0 || len(w.runner.killed) != 0 {
		t.Errorf("open = %d, killed %v, want neither", open(), w.runner.killed)
	}
}

// TestARunnerThatCannotFindIsUnknown: a Runner without FindByToken knows nothing about a
// start whose pid is not recorded.
func TestARunnerThatCannotFindIsUnknown(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.abandonUnnamed(t)
	launch.SettleWith(w.st, struct{ spawn.Runner }{w.runner}, nil)
	w.settle(t)
	w.wantRound(t, 1, 0, 0)
	if rows := w.rows(t); len(rows) != 1 {
		t.Errorf("rows = %d, want the start kept", len(rows))
	}
}

// TestTheTokenIsNeverShown looks for it wherever a person or another machine can read.
func TestTheTokenIsNeverShown(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.abandonUnnamed(t)
	token := string(w.runner.procs[0].Token)
	w.runner.findErr = spawn.ErrRunnerUnknown
	err := w.st.WithLock(func(tx *store.Tx) error { _, err := w.start(t, tx); return err })
	if err == nil || strings.Contains(err.Error(), token) {
		t.Errorf("error = %v, want one without the token", err)
	}
	w.runner.findErr = nil
	w.clock = w.clock.Add(time.Minute)
	w.settle(t)
	w.wantRound(t, 2, 4001, 1)
	if err := w.st.Close(); err != nil {
		t.Fatal(err)
	}

	var holds []string
	if err := filepath.WalkDir(w.st.Root(), func(path string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(body), token) {
			holds = append(holds, e.Name())
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// The token does have to be in the private file, or the search proves nothing.
	if len(holds) == 0 || slices.ContainsFunc(holds, func(f string) bool { return !strings.HasPrefix(f, "private.db") }) {
		t.Errorf("the token is in %v, want it in the private file alone", holds)
	}
}

// TestAStartWithoutTheLockIsRefused: nothing could save what it started.
func TestAStartWithoutTheLockIsRefused(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	s := launch.Starter{Runner: w.runner, Now: time.Now}
	if _, err := s.Start(t.Context(), spawn.ProcSpec{}, launch.Intent{Part: store.PartRound}); !errors.Is(err, launch.ErrNotRecorded) || len(w.runner.procs) != 0 {
		t.Errorf("Start = %v with %d processes, want it refused", err, len(w.runner.procs))
	}
}

// TestAProcessThatCannotBeStoppedKeepsItsRecord: the next lock tries again.
func TestAProcessThatCannotBeStoppedKeepsItsRecord(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.abandon(t)
	b := w.load(t)
	b.Round = 5
	if err := storetest.At(t, w.st.Root()).Save(b); err != nil {
		t.Fatal(err)
	}
	w.runner.killErr = errors.New("still there")
	w.settle(t)
	if rows := w.rows(t); len(rows) != 1 {
		t.Fatalf("rows = %d, want the one that runs", len(rows))
	}
	w.runner.killErr = nil
	w.clock = w.clock.Add(time.Minute)
	w.settle(t)
	if rows := w.rows(t); len(rows) != 0 {
		t.Errorf("rows = %d after the process was stopped", len(rows))
	}
}

// TestARecordThatStaysAfterAFailedStartIsCleared: the error of the start is what counts.
func TestARecordThatStaysAfterAFailedStartIsCleared(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.refuse(t, "DELETE")
	w.runner.startErr = errors.New("no such binary")
	err := w.st.WithLock(func(tx *store.Tx) error { _, err := w.start(t, tx); return err })
	if !errors.Is(err, w.runner.startErr) {
		t.Errorf("Start = %v, want the runner's own error", err)
	}
	if _, err := dbtest.RawOpen(t, db.PrivatePath(w.st.StoresDir())).Exec(`DROP TRIGGER refuse`); err != nil {
		t.Fatal(err)
	}
	w.settle(t)
	if rows := w.rows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want none", len(rows))
	}
}
