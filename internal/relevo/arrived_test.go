package relevo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/machinesync"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// exchangeOf pairs rt with src's machine, and is what it takes the changes of that one with.
func exchangeOf(t *testing.T, rt Runtime, src *db.DB) machinesync.Deps {
	t.Helper()
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	files, err := filestore.Open(db.FilesDir(d.Dir()))
	if err != nil {
		t.Fatal(err)
	}
	m, ok, err := src.KnownMachine(src.Machine())
	if err != nil || !ok {
		t.Fatalf("the other machine: %t, %v", ok, err)
	}
	if err := d.Tx(func(tx *db.Tx) error { return tx.MachinePair(time.Now(), m.ID, m.Name, m.PublicKey) }); err != nil {
		t.Fatal(err)
	}
	return machinesync.Deps{DB: d, Files: files, Config: rt.Config, Now: time.Now, Peer: src.Machine(), Peers: d}
}

// arrives gives rt every change of from's machine, with the files, as an exchange does. kept is
// how many of them rt could store and not do.
func arrives(t *testing.T, rt, from Runtime) (kept int) {
	t.Helper()
	src, err := from.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	deps, theirs := exchangeOf(t, rt, src), filestore.At(db.FilesDir(src.Dir()))
	heads, err := changes.Heads(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range heads {
		entries, err := changes.Read(src, h.List, 0, 1<<30)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			out, err := machinesync.Receive(deps, e)
			if err == nil && out.State == machinesync.NeedsFiles {
				for _, hash := range out.Files {
					r, err := theirs.Open(hash)
					if err != nil {
						t.Fatal(err)
					}
					if _, _, err := deps.Files.Put(r); err != nil {
						t.Fatal(err)
					}
					_ = r.Close() // it was only read
				}
				out, err = machinesync.Receive(deps, e)
			}
			switch {
			case err == nil && out.State == machinesync.Kept:
				kept++
			case err != nil || out.State != machinesync.Applied:
				t.Fatalf("entry %d (%s %s) = %+v, %v", e.Number, e.Kind, e.Key, out, err)
			}
		}
	}
	if err := machinesync.Settle(deps); err != nil {
		t.Fatal(err)
	}
	return kept
}

// TestWhatArrivesIsNeverLiveHere gives a machine what another one has while that one works:
// a running round, a running chain with its members, a binding that is done and one that is
// off the list. Nothing of it may be started, stopped, ended or swept by the daemon or by a
// person's command here, and nothing of it becomes a change of this machine's own.
func TestWhatArrivesIsNeverLiveHere(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	laptop, _ := chainRuntime(t)
	for _, name := range []string{"api", "web", "old"} {
		if _, err := Bind(ctx, laptop, BindOptions{Name: name, MasterMindID: testMasterMindName, CWD: t.TempDir(), NoFeature: true}); err != nil {
			t.Fatalf("Bind %s: %v", name, err)
		}
		if _, err := Send(ctx, laptop, name, writePlan(t, "build it"), SendOptions{}); err != nil {
			t.Fatalf("Send %s: %v", name, err)
		}
	}
	startedChain(t, laptop, ChainOptions{Name: "shop"})
	if _, err := Done(ctx, laptop, "web"); err != nil {
		t.Fatalf("Done: %v", err)
	}
	if _, err := UnbindWith(ctx, laptop, "old", false, true); err != nil {
		t.Fatalf("Unbind: %v", err)
	}
	if n := len(laptop.Runner.(*fakeRunner).specs); n < 4 {
		t.Fatalf("the laptop runs %d rounds, want four or more", n)
	}

	zen, _ := chainRuntime(t)
	if kept := arrives(t, zen, laptop); kept > 0 {
		t.Fatalf("%d changes of the laptop are only kept", kept)
	}
	d, err := zen.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	zen.DB = d
	before := dbtest.SharedRows(t, d)
	if text := strings.Join(before, "\n"); !strings.Contains(text, "name=shop phase=build") || !strings.Contains(text, "binding_name=api") {
		t.Fatalf("the laptop's bindings and chain are not here:\n%s", text)
	}

	if wrong := dbtest.Miscopied(t, d); len(wrong) > 0 {
		t.Errorf("the rows are not what the laptop's list says:\n%s", strings.Join(wrong, "\n"))
	}
	ticksForDays(t, zen)
	for what, do := range map[string]func(name string) error{
		"send":         func(name string) error { _, err := Send(ctx, zen, name, writePlan(t, "no"), SendOptions{}); return err },
		"stop":         func(name string) error { _, err := Stop(ctx, zen, name, StopOptions{}); return err },
		"done":         func(name string) error { _, err := Done(ctx, zen, name); return err },
		"unbind":       func(name string) error { _, err := UnbindWith(ctx, zen, name, false, true); return err },
		"archive":      func(name string) error { _, err := zen.Store.Archive(name); return err },
		"chain stop":   func(name string) error { _, err := ChainStop(ctx, zen, name); return err },
		"chain resume": func(name string) error { _, err := ChainResume(ctx, zen, ResumeOptions{Name: name}); return err },
	} {
		for _, name := range []string{"api", "web", "old", "shop"} {
			if err := do(name); err == nil {
				t.Errorf("%s %s went through", what, name)
			}
			// A chain has no name with a machine in it, so nobody can ask for one of another's.
			theirs := mustMachine(t, laptop) + "/" + name
			if err := do(theirs); err == nil || !strings.HasPrefix(what, "chain") && !errors.Is(err, store.ErrOtherMachine) {
				t.Errorf("%s %s = %v, want it refused as the laptop's", what, theirs, err)
			}
		}
	}
	for _, name := range []string{"api", "shop"} {
		row, found, err := d.OtherMachinesBinding(mustMachine(t, laptop), name)
		if err != nil || !found {
			t.Fatalf("%s: %v, %v", name, found, err)
		}
		if err := d.Tx(func(tx *db.Tx) error { return tx.BindingPurge(row.ID) }); !errors.Is(err, db.ErrNotPurgeable) {
			t.Errorf("purge of %s = %v, want %v", name, err, db.ErrNotPurgeable)
		}
	}
	if rep, err := Status(ctx, zen); err != nil || len(rep.Bindings) != 0 {
		t.Errorf("Status = %+v, %v, want nothing listed", rep, err)
	}
	if left, err := zen.Store.List(); err != nil || len(left) != 0 {
		t.Errorf("List = %v, %v, want none", left, err)
	}

	runner := zen.Runner.(*fakeRunner)
	if len(runner.specs)+len(runner.kills) > 0 {
		t.Errorf("started %v and stopped %v, want nothing", runner.specs, runner.kills)
	}
	if after := dbtest.SharedRows(t, d); !slices.Equal(after, before) {
		t.Errorf("the rows changed:\nbefore %s\nafter  %s", strings.Join(before, "\n"), strings.Join(after, "\n"))
	}
	heads, err := changes.Heads(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range heads {
		if h.Machine == d.Machine() && h.Number != 2 {
			t.Errorf("this machine told of %d changes of its own, want itself and whom it was paired with", h.Number)
		}
	}
}

// ticksForDays lets a daemon work, and one that was started again, until everything that waits
// for a time has had it.
func ticksForDays(t *testing.T, rt Runtime) {
	t.Helper()
	now := baseTime
	rt.Now = func() time.Time { return now }
	for range 2 {
		daemon := NewDaemon(rt, time.Second)
		for _, later := range []time.Duration{0, time.Second, 10 * time.Minute, 24 * time.Hour, 30 * 24 * time.Hour} {
			now = now.Add(later)
			if err := daemon.Tick(context.Background()); err != nil {
				t.Errorf("Tick after %v: %v", now.Sub(baseTime), err)
			}
		}
	}
}

func mustMachine(t *testing.T, rt Runtime) string {
	t.Helper()
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	return d.Machine()
}

// copyOf is the store as a restored copy of its folder has it.
func copyOf(t *testing.T, st *store.Store) *store.Store {
	t.Helper()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "restored")
	if err := os.CopyFS(root, os.DirFS(st.Root())); err != nil {
		t.Fatal(err)
	}
	return storetest.At(t, root)
}

// TestAnOldCopyKeepsWorkingByItself restores a copy of a machine that was made while a round ran,
// which the machine then closed and went on after. Another machine that knows of that tells the
// copy so. Nothing here changes by it: the copy closes that round, sends and closes the next
// one, and seals both, as if it had met nobody.
func TestAnOldCopyKeepsWorkingByItself(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	laptop, _ := chainRuntime(t)
	if _, err := Bind(ctx, laptop, BindOptions{Name: "api", MasterMindID: testMasterMindName, CWD: t.TempDir(), NoFeature: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := Send(ctx, laptop, "api", writePlan(t, "the plan of round 1"), SendOptions{}); err != nil {
		t.Fatal(err)
	}
	copied, _ := chainRuntime(t)
	copied.Store = copyOf(t, laptop.Store)
	laptop.Store = storetest.At(t, laptop.Store.Root())
	closes(t, laptop, 1, "it went on, one")
	sendsAndCloses(t, laptop, 2, "it went on, two")
	zen, _ := chainRuntime(t)
	arrives(t, zen, laptop)

	src, err := zen.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	d, err := copied.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	copied.DB = d
	heads, err := changes.Heads(src)
	if err != nil {
		t.Fatal(err)
	}
	deps := exchangeOf(t, copied, src)
	before := dbtest.SharedRows(t, d)
	if _, _, err := machinesync.Compare(deps, heads, func(string, int64) ([32]byte, bool, error) { return [32]byte{}, false, nil }); !errors.Is(err, machinesync.ErrOldCopy) {
		t.Fatalf("Compare = %v, want ErrOldCopy", err)
	}
	if after := dbtest.SharedRows(t, d); !slices.Equal(after, before) {
		t.Errorf("the rows changed:\nbefore %s\nafter  %s", strings.Join(before, "\n"), strings.Join(after, "\n"))
	}

	if rep, err := Status(ctx, copied); err != nil || !rep.OldCopy || len(rep.Bindings) != 1 {
		t.Errorf("Status = %+v, %v, want the binding and that this is an old copy", rep, err)
	}
	if rep, err := Status(ctx, zen); err != nil || rep.OldCopy {
		t.Errorf("Status of the other machine = %+v, %v, want no old copy", rep, err)
	}

	closes(t, copied, 1, "the copy, one")
	sendsAndCloses(t, copied, 2, "the copy, two")
	if _, err := Done(ctx, copied, "api"); err != nil {
		t.Fatalf("Done: %v", err)
	}
	b, err := copied.Store.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	if err := copied.Store.WithLock(func(tx *store.Tx) error { sealRounds(copied.Store, tx, b); return nil }); err != nil {
		t.Fatal(err)
	}
	for n, want := range map[int]string{1: "the copy, one", 2: "the copy, two"} {
		if _, err := os.Stat(copied.Store.ReportPath("api", n)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the report of round %d is still a working file: %v", n, err)
		}
		if got, err := copied.Store.ReadFile(copied.Store.ReportPath("api", n)); err != nil || !strings.Contains(string(got), want) {
			t.Errorf("the report of round %d = %q, %v, want %q", n, got, err, want)
		}
	}
}

// TestLookingForAnOldCopyMakesNoStores pins that a status leaves an empty root empty.
func TestLookingForAnOldCopyMakesNoStores(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "state")
	if MachineReport(Runtime{Store: storetest.At(t, root)}).OldCopy {
		t.Error("a root without stores has an old copy")
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("it left something in the root: %v", err)
	}
}

// sendsAndCloses sends round n of api and closes it with report.
func sendsAndCloses(t *testing.T, rt Runtime, n int, report string) {
	t.Helper()
	res, err := Send(context.Background(), rt, "api", writePlan(t, "plan of "+report), SendOptions{})
	if err != nil || res.Round != n {
		t.Fatalf("Send = round %d, %v; want round %d", res.Round, err, n)
	}
	closes(t, rt, n, report)
}

// closes closes round n of api with report, which goes on to the next.
func closes(t *testing.T, rt Runtime, n int, report string) {
	t.Helper()
	writeCloseReport(t, rt, "api", n, report)
	b, err := rt.Store.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	if got, closed := closeOnMarkerUnderLock(t, rt, b); !closed || got.Round != n+1 {
		t.Fatalf("closed %v into round %d, want round %d", closed, got.Round, n+1)
	}
}
