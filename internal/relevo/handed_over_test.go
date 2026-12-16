package relevo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

const otherMachine = "other-machine-id"

// giveAway makes another machine the writer of name, the way a binding that
// changed hands is stored: both of its roots name their writer, and this machine
// remembers that they left. An empty kind leaves out that memory.
func giveAway(t *testing.T, d *db.DB, name, kind string) {
	t.Helper()
	if err := d.Tx(func(tx *db.Tx) error {
		if _, err := tx.UpsertBinding(db.Binding{Name: name, CWD: "/repo", BuilderMode: "headless", CreatedAt: baseTime, IngestSource: db.IngestLive}); err != nil {
			return err
		}
		if err := tx.InstallationTouch(otherMachine, "workshop", baseTime); err != nil {
			return err
		}
		roots, found, err := tx.LiveRoots("", name)
		if err != nil || !found {
			t.Errorf("LiveRoots(%s) = found %v, %v", name, found, err)
			return err
		}
		for table, id := range map[string]string{"binding_record": roots.RecordID, "binding": roots.BindingID} {
			if err := tx.SetRootWriter(table, id, otherMachine); err != nil {
				return err
			}
			if kind == "" {
				continue
			}
			if err := tx.RecordBindingLeft(db.BindingLeft{RootID: id, Name: name, ToWriter: otherMachine, Kind: kind, At: baseTime}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("give %s away: %v", name, err)
	}
}

// receive makes name a binding another machine created and gave to this one.
func receive(t *testing.T, path, name string) {
	t.Helper()
	raw, err := db.OpenRaw(path)
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	defer func() { _ = raw.Close() }()
	for _, table := range []string{"binding_record", "binding"} {
		if _, err := raw.Exec(`UPDATE `+table+` SET writer = origin WHERE name = ? AND writer = ''`, name); err != nil {
			t.Fatalf("set the writer of %s: %v", table, err)
		}
		if _, err := raw.Exec(`UPDATE `+table+` SET origin = ? WHERE name = ?`, otherMachine, name); err != nil {
			t.Fatalf("set the creator of %s: %v", table, err)
		}
	}
}

// newHandedRuntime is a machine with one binding, webshop, one closed round and
// its report, then changed hands by change.
func newHandedRuntime(t *testing.T, change func(t *testing.T, d *db.DB)) Runtime {
	t.Helper()
	ctx := context.Background()
	rt := newTestRuntime(t, &fakeGit{repoFactsOrigin: "https://github.com/acme/webshop.git", branchExists: true})
	b, err := Bind(ctx, rt, BindOptions{Name: "webshop", Candidate: testOpencodeRef, MasterMindID: testMasterMindName, CWD: "/repo"})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	b.Round = 1
	if err := rt.Store.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	for _, e := range []store.LogEntry{
		{Round: 1, TS: baseTime, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true},
		{Round: 1, TS: baseTime, Direction: store.DirToMasterMind, Kind: store.KindReport, Confirmed: true},
	} {
		if err := rt.Store.AppendLog("webshop", e); err != nil {
			t.Fatalf("AppendLog: %v", err)
		}
	}
	writeFileAt(t, rt.Store.ReportPath("webshop", 1), "the report of round 1\n", 0o644)
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		_, err := tx.SealRound("webshop", 1)
		return err
	}); err != nil {
		t.Fatalf("SealRound: %v", err)
	}
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatalf("DB: %v", err)
	}
	rt.DB = d
	change(t, d)
	return rt
}

func left(kind string) func(*testing.T, *db.DB) {
	return func(t *testing.T, d *db.DB) { giveAway(t, d, "webshop", kind) }
}

// handedRow is the stored state a close of a given-away binding must not touch.
func handedRow(t *testing.T, rt Runtime) []string {
	t.Helper()
	raw, err := db.OpenRaw(rt.Store.DBPath())
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	defer func() { _ = raw.Close() }()
	var out []string
	for _, query := range []string{
		`SELECT id || writer || origin || state || record_json || coalesce(archived_at, '-') FROM binding_record`,
		`SELECT id || writer || origin || coalesce(archived_at, '-') FROM binding`,
		`SELECT record_id || seq || entry_json FROM binding_event ORDER BY seq`,
		`SELECT record_id || name FROM round_file ORDER BY name`,
	} {
		out = append(out, queryStrings(t, raw, query)...)
	}
	return out
}

// TestAGivenAwayBindingStillReadsAndLists covers data written before a binding
// could no longer change hands: the history this machine holds stays readable,
// and the verbs that would write it say who does.
func TestAGivenAwayBindingStillReadsAndLists(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{db.LeftHandover, db.LeftTakeover} {
		t.Run(kind, func(t *testing.T) {
			rt := newHandedRuntime(t, left(kind))
			rep, err := Status(ctx, rt)
			if err != nil || len(rep.Bindings) != 0 || len(rep.HandedOver) != 1 {
				t.Fatalf("Status = %+v, %v, want the one handed-over row", rep, err)
			}
			if row := rep.HandedOver[0]; row.Name != "webshop" || row.To != "workshop" || row.Kind != kind {
				t.Errorf("row = %+v, want webshop to workshop by %s", row, kind)
			}
			res, err := Show(ctx, rt, ShowOptions{Name: "webshop", Section: ShowReport})
			if err != nil || !strings.Contains(res.Text, "the report of round 1") {
				t.Errorf("Show = %q, %v, want round 1's report", res.Text, err)
			}
			if err := NewDaemon(rt, time.Second).Tick(ctx); err != nil {
				t.Errorf("Tick: %v", err)
			}
			for what, opts := range map[string]BindOptions{
				"resume": {Name: "webshop", Resume: true, MasterMindID: testMasterMindName, CWD: "/repo"},
				"bind":   {Name: "webshop", Candidate: testOpencodeRef, MasterMindID: testMasterMindName, CWD: "/repo2"},
			} {
				_, err := Bind(ctx, rt, opts)
				if !errors.Is(err, store.ErrHandedOver) || !strings.Contains(err.Error(), "workshop") {
					t.Errorf("%s = %v, want a refusal naming workshop", what, err)
				}
			}
		})
	}
}

// TestAGivenAwayReadersRoundStillReads covers a reader, whose report is a file of
// its artifact directory: the list, one file and the report all come from this
// machine's copy, also when an older binding of the name is archived here.
func TestAGivenAwayReadersRoundStillReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, older := range []bool{false, true} {
		for _, kind := range []string{db.LeftHandover, ""} {
			t.Run(fmt.Sprintf("left by %q, older archived %v", kind, older), func(t *testing.T) {
				t.Parallel()
				st := storetest.New(t)
				if older {
					if err := st.Save(store.Binding{Name: "rev", CWD: "/older", Round: 1, State: store.StateDone}); err != nil {
						t.Fatalf("Save: %v", err)
					}
					if _, err := st.Archive("rev"); err != nil {
						t.Fatalf("Archive: %v", err)
					}
				}
				seedArtifactRoundIn(t, st, "rev")
				if err := st.WithLock(func(tx *store.Tx) error { _, err := tx.SealRound("rev", 1); return err }); err != nil {
					t.Fatalf("SealRound: %v", err)
				}
				d, err := st.DB()
				if err != nil {
					t.Fatalf("DB: %v", err)
				}
				giveAway(t, d, "rev", kind)
				rt := Runtime{Store: st, Now: func() time.Time { return baseTime }}

				res, err := Show(ctx, rt, ShowOptions{Name: "rev", Section: ShowArtifacts})
				if err != nil || len(res.Artifacts) != 2 || res.Artifacts[0].Rel != "findings.md" || res.Artifacts[0].Size == 0 {
					t.Errorf("artifacts = %+v, %v, want findings.md first of two", res.Artifacts, err)
				}
				if res.WrittenBy != "workshop" || res.Archived {
					t.Errorf("written by %q, archived %v, want workshop and not archived", res.WrittenBy, res.Archived)
				}
				res, err = Show(ctx, rt, ShowOptions{Name: "rev", Section: ShowArtifacts, ArtifactRel: "site/index.html"})
				if err != nil || res.Text != "<html>\n" {
					t.Errorf("one artifact = %q, %v, want the page", res.Text, err)
				}
				for _, section := range []ShowSection{ShowReport, ShowOutput} {
					res, err = Show(ctx, rt, ShowOptions{Name: "rev", Section: section})
					if err != nil || !strings.Contains(res.Text, "# the findings") {
						t.Errorf("%s = %q, %v, want the findings", section, res.Text, err)
					}
				}
			})
		}
	}
}

// TestClosingAGivenAwayBindingOnlyTakesItOffTheList pins what done and unbind do
// to a record another machine writes: nothing. The name stays that binding's, so
// a fresh bind is refused in words, and a second close has nothing left to do.
func TestClosingAGivenAwayBindingOnlyTakesItOffTheList(t *testing.T) {
	ctx := context.Background()
	closers := map[string]func(Runtime) (string, string, error){
		"done": func(rt Runtime) (string, string, error) {
			res, err := Done(ctx, rt, "webshop")
			return res.WrittenBy, DoneText("webshop", res), err
		},
		"unbind": func(rt Runtime) (string, string, error) {
			res, err := UnbindWith(ctx, rt, "webshop", false, false)
			return res.WrittenBy, UnbindText("webshop", res), err
		},
		"unbind --archive": func(rt Runtime) (string, string, error) {
			res, err := UnbindWith(ctx, rt, "webshop", true, false)
			return res.WrittenBy, UnbindText("webshop", res), err
		},
	}
	for what, closeIt := range closers {
		for _, kind := range []string{db.LeftHandover, db.LeftTakeover} {
			t.Run(what+" after a "+kind, func(t *testing.T) {
				rt := newHandedRuntime(t, left(kind))
				before := handedRow(t, rt)
				who, text, err := closeIt(rt)
				if err != nil || who != "workshop" || !strings.Contains(text, "workshop writes it") {
					t.Fatalf("%s = %q, %q, %v, want it closed and workshop named", what, who, text, err)
				}
				if after := handedRow(t, rt); strings.Join(after, "\n") != strings.Join(before, "\n") {
					t.Errorf("%s changed the record:\nbefore %v\nafter  %v", what, before, after)
				}
				rep, err := Status(ctx, rt)
				if err != nil || len(rep.Bindings)+len(rep.HandedOver) != 0 {
					t.Errorf("Status after %s = %+v, %v, want nothing listed", what, rep, err)
				}
				res, err := Show(ctx, rt, ShowOptions{Name: "webshop", Section: ShowReport})
				if err != nil || !strings.Contains(res.Text, "the report of round 1") {
					t.Errorf("Show after %s = %q, %v, want round 1's report", what, res.Text, err)
				}
				_, err = Bind(ctx, rt, BindOptions{Name: "webshop", Candidate: testOpencodeRef, MasterMindID: testMasterMindName, CWD: "/repo2"})
				if !errors.Is(err, store.ErrHandedOver) || !strings.Contains(err.Error(), "belongs to workshop") {
					t.Errorf("a fresh bind after %s = %v, want the name refused in words", what, err)
				}
				if who, _, err := closeIt(rt); who != "" || !errors.Is(err, store.ErrHandedOver) {
					t.Errorf("a second %s = %q, %v, want a refusal", what, who, err)
				}
			})
		}
	}
}

// TestACloseThatCannotForgetIsReported pins that a close which changed nothing
// does not say it did.
func TestACloseThatCannotForgetIsReported(t *testing.T) {
	rt := newHandedRuntime(t, left(db.LeftHandover))
	raw, err := db.OpenRaw(rt.Store.DBPath())
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	mustExec(t, raw, `CREATE TRIGGER test_keep BEFORE DELETE ON sync_binding_left BEGIN SELECT RAISE(ABORT, 'kept'); END`)
	res, err := UnbindWith(context.Background(), rt, "webshop", false, false)
	if err == nil || !strings.Contains(err.Error(), "kept") || res.WrittenBy != "" {
		t.Errorf("UnbindWith = %+v, %v, want the failed write reported", res, err)
	}
}

func mustExec(t *testing.T, raw *sql.DB, stmt string) {
	t.Helper()
	if _, err := raw.Exec(stmt); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

// TestAReceivedBindingIsAnOrdinaryOne covers a binding another machine created
// and this one writes: it lists, reads, resumes and closes like any other.
func TestAReceivedBindingIsAnOrdinaryOne(t *testing.T) {
	ctx := context.Background()
	fresh := func(t *testing.T) Runtime {
		return newHandedRuntime(t, func(t *testing.T, d *db.DB) { receive(t, d.Path(), "webshop") })
	}
	rt := fresh(t)
	rep, err := Status(ctx, rt)
	if err != nil || len(rep.Bindings) != 1 || len(rep.HandedOver) != 0 {
		t.Fatalf("Status = %+v, %v, want one live row", rep, err)
	}
	res, err := Show(ctx, rt, ShowOptions{Name: "webshop", Section: ShowReport})
	if err != nil || !strings.Contains(res.Text, "the report of round 1") {
		t.Errorf("Show = %q, %v, want round 1's report", res.Text, err)
	}
	if err := NewDaemon(rt, time.Second).Tick(ctx); err != nil {
		t.Errorf("Tick: %v", err)
	}
	if _, err := Bind(ctx, rt, BindOptions{Name: "webshop", Resume: true, MasterMindID: testMasterMindName, CWD: "/repo"}); err != nil {
		t.Errorf("resume: %v", err)
	}
	if res, err := Done(ctx, rt, "webshop"); err != nil || res.WrittenBy != "" {
		t.Errorf("Done = %+v, %v", res, err)
	}
	if b, err := rt.Store.Load("webshop"); err != nil || b.State != store.StateDone {
		t.Errorf("after Done: state %q, %v, want done", b.State, err)
	}
	if res, err := UnbindWith(ctx, rt, "webshop", true, false); err != nil || !res.Archived {
		t.Errorf("unbind --archive = %+v, %v, want it archived", res, err)
	}
	if _, err := UnbindWith(ctx, fresh(t), "webshop", false, false); err != nil {
		t.Errorf("unbind: %v", err)
	}
}

// TestAnotherMachinesBindingLeavesItsNameFree covers a record this machine only
// holds a copy of, which another machine created and writes: the name is not
// taken here.
func TestAnotherMachinesBindingLeavesItsNameFree(t *testing.T) {
	ctx := context.Background()
	rt := newHandedRuntime(t, func(t *testing.T, d *db.DB) {
		giveAway(t, d, "webshop", "")
		raw, err := db.OpenRaw(d.Path())
		if err != nil {
			t.Fatalf("OpenRaw: %v", err)
		}
		defer func() { _ = raw.Close() }()
		mustExec(t, raw, `UPDATE binding_record SET origin = writer`)
		mustExec(t, raw, `UPDATE binding SET origin = writer`)
	})
	if rep, err := Status(ctx, rt); err != nil || len(rep.Bindings)+len(rep.HandedOver) != 0 {
		t.Fatalf("Status = %+v, %v, want nothing listed", rep, err)
	}
	if _, err := rt.Store.Load("webshop"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Load = %v, want not found", err)
	}
	if _, err := Bind(ctx, rt, BindOptions{Name: "webshop", Candidate: testOpencodeRef, MasterMindID: testMasterMindName, CWD: "/repo2"}); err != nil {
		t.Errorf("a fresh bind of the name: %v", err)
	}
}
