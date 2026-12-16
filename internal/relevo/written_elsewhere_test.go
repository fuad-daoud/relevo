package relevo

import (
	"context"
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

// setRoots changes both roots of name, its record and its history mirror, the way a
// binding that changed hands is stored.
func setRoots(t *testing.T, path, name string, sets ...string) {
	t.Helper()
	raw, err := db.OpenRaw(path)
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	defer func() { _ = raw.Close() }()
	for _, set := range sets {
		for _, table := range []string{"binding_record", "binding"} {
			if _, err := raw.Exec(`UPDATE `+table+` SET `+set+` WHERE name = ?`, name); err != nil {
				t.Fatalf("%s of %s: %v", set, table, err)
			}
		}
	}
}

// giveAway makes another machine, labelled workshop, the writer of a binding this
// one created.
func giveAway(t *testing.T, d *db.DB, name string) {
	t.Helper()
	if err := d.Tx(func(tx *db.Tx) error {
		if _, err := tx.UpsertBinding(db.Binding{Name: name, CWD: "/repo", BuilderMode: "headless", CreatedAt: baseTime, IngestSource: db.IngestLive}); err != nil {
			return err
		}
		return tx.InstallationTouch(otherMachine, "workshop", baseTime)
	}); err != nil {
		t.Fatalf("give %s away: %v", name, err)
	}
	setRoots(t, d.Path(), name, `writer = '`+otherMachine+`'`)
}

// receive makes name a binding another machine created and gave to this one.
func receive(t *testing.T, path, name string) {
	t.Helper()
	setRoots(t, path, name, `writer = origin`, `origin = '`+otherMachine+`'`)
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

// TestABindingAnotherMachineWritesIsReadOnlyHere pins what this machine does with a
// binding it created and another one writes: it is not listed and its rounds still
// read, while done, unbind, a resume and a fresh bind of the name are refused, name
// the machine and change nothing.
func TestABindingAnotherMachineWritesIsReadOnlyHere(t *testing.T) {
	ctx := context.Background()
	rt := newHandedRuntime(t, func(t *testing.T, d *db.DB) { giveAway(t, d, "webshop") })
	before := handedRow(t, rt)

	for what, write := range map[string]func() error{
		"done":             func() error { _, err := Done(ctx, rt, "webshop"); return err },
		"unbind":           func() error { _, err := UnbindWith(ctx, rt, "webshop", false, false); return err },
		"unbind --archive": func() error { _, err := UnbindWith(ctx, rt, "webshop", true, true); return err },
		"resume": func() error {
			_, err := Bind(ctx, rt, BindOptions{Name: "webshop", Resume: true, MasterMindID: testMasterMindName, CWD: "/repo"})
			return err
		},
		"bind": func() error {
			_, err := Bind(ctx, rt, BindOptions{Name: "webshop", Candidate: testOpencodeRef, MasterMindID: testMasterMindName, CWD: "/repo2"})
			return err
		},
	} {
		if err := write(); !errors.Is(err, store.ErrWrittenElsewhere) || !strings.Contains(err.Error(), "belongs to workshop") {
			t.Errorf("%s = %v, want a refusal naming workshop", what, err)
		}
	}
	if err := NewDaemon(rt, time.Second).Tick(ctx); err != nil {
		t.Errorf("Tick: %v", err)
	}
	if after := handedRow(t, rt); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Errorf("the record changed:\nbefore %v\nafter  %v", before, after)
	}

	if rep, err := Status(ctx, rt); err != nil || len(rep.Bindings) != 0 {
		t.Errorf("Status = %+v, %v, want nothing listed", rep, err)
	}
	res, err := Show(ctx, rt, ShowOptions{Name: "webshop", Section: ShowReport})
	if err != nil || !strings.Contains(res.Text, "the report of round 1") {
		t.Errorf("Show = %q, %v, want round 1's report", res.Text, err)
	}
}

// TestAReadersRoundWrittenElsewhereStillReads covers a reader, whose report is a file of
// its artifact directory: the list, one file and the report all come from this
// machine's copy, also when an older binding of the name is archived here.
func TestAReadersRoundWrittenElsewhereStillReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, older := range []bool{false, true} {
		t.Run(fmt.Sprintf("older archived %v", older), func(t *testing.T) {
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
			giveAway(t, d, "rev")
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

// TestAReceivedBindingIsAnOrdinaryOne covers a binding another machine created
// and this one writes: it lists, reads, resumes and closes like any other.
func TestAReceivedBindingIsAnOrdinaryOne(t *testing.T) {
	ctx := context.Background()
	fresh := func(t *testing.T) Runtime {
		return newHandedRuntime(t, func(t *testing.T, d *db.DB) { receive(t, d.Path(), "webshop") })
	}
	rt := fresh(t)
	rep, err := Status(ctx, rt)
	if err != nil || len(rep.Bindings) != 1 {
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
	if _, err := Done(ctx, rt, "webshop"); err != nil {
		t.Errorf("Done: %v", err)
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
		giveAway(t, d, "webshop")
		setRoots(t, d.Path(), "webshop", `origin = writer`)
	})
	if rep, err := Status(ctx, rt); err != nil || len(rep.Bindings) != 0 {
		t.Fatalf("Status = %+v, %v, want nothing listed", rep, err)
	}
	if _, err := rt.Store.Load("webshop"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Load = %v, want not found", err)
	}
	if _, err := Bind(ctx, rt, BindOptions{Name: "webshop", Candidate: testOpencodeRef, MasterMindID: testMasterMindName, CWD: "/repo2"}); err != nil {
		t.Errorf("a fresh bind of the name: %v", err)
	}
}
