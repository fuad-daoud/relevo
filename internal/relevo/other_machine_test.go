package relevo

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

const otherMachine = "01LAPTOP"

// laptopRuntime is a machine that has another one's binding, webshop, with one closed
// round and its report. It returns the binding's id too.
func laptopRuntime(t *testing.T) (Runtime, string) {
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
	return rt, storetest.GiveAway(t, rt.Store, "webshop", otherMachine, "laptop")
}

// historyRows is everything stored of every binding, as text.
func historyRows(t *testing.T, rt Runtime) []string {
	t.Helper()
	raw := dbtest.RawOpen(t, db.SharedPath(rt.Store.StoresDir()))
	var out []string
	for _, query := range []string{
		`SELECT id || machine || owner || name || state || round || doc || local_doc || coalesce(removed_at, '-') || updated_at FROM binding`,
		`SELECT binding_id || number || outcome || coalesce(closed_at, '-') FROM round ORDER BY number`,
		`SELECT binding_id || seq || entry || confirmed FROM event ORDER BY seq`,
		`SELECT binding_id || name || hash FROM round_file ORDER BY name`,
	} {
		out = append(out, queryStrings(t, raw, query)...)
	}
	return out
}

// TestAnotherMachinesBindingIsReadOnly pins what this machine does with a binding the
// laptop writes: it is not listed and its rounds still read, while each verb that would
// change it is refused, names the laptop and changes nothing.
func TestAnotherMachinesBindingIsReadOnly(t *testing.T) {
	ctx := context.Background()
	rt, _ := laptopRuntime(t)
	before := historyRows(t, rt)

	for what, write := range map[string]func(name string) error{
		"save": func(name string) error {
			return rt.Store.Save(store.Binding{Name: name, CWD: "/repo", Round: 9, State: store.StateActive})
		},
		"send": func(name string) error {
			_, err := Send(ctx, rt, name, writePlan(t, "do it"), SendOptions{})
			return err
		},
		"done":             func(name string) error { _, err := Done(ctx, rt, name); return err },
		"unbind":           func(name string) error { _, err := UnbindWith(ctx, rt, name, false, false); return err },
		"unbind --archive": func(name string) error { _, err := UnbindWith(ctx, rt, name, true, true); return err },
		"stop":             func(name string) error { _, err := Stop(ctx, rt, name, StopOptions{}); return err },
	} {
		if err := write("laptop/webshop"); !errors.Is(err, store.ErrOtherMachine) || !strings.Contains(err.Error(), "belongs to laptop") {
			t.Errorf("%s = %v, want a refusal naming the laptop", what, err)
		}
	}
	if err := NewDaemon(rt, time.Second).Tick(ctx); err != nil {
		t.Errorf("Tick: %v", err)
	}
	if after := historyRows(t, rt); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Errorf("the binding changed:\nbefore %v\nafter  %v", before, after)
	}

	if rep, err := Status(ctx, rt); err != nil || len(rep.Bindings) != 0 {
		t.Errorf("Status = %+v, %v, want nothing listed", rep, err)
	}
	for name, by := range map[string]string{"laptop/webshop": "laptop", otherMachine + "/webshop": otherMachine, "webshop": ""} {
		res, err := Show(ctx, rt, ShowOptions{Name: name, Section: ShowReport})
		if err != nil || !strings.Contains(res.Text, "the report of round 1") || res.WrittenBy != by {
			t.Errorf("Show(%s) = %q by %q, %v, want round 1's report by %q", name, res.Text, res.WrittenBy, err, by)
		}
	}
}

// TestAnotherMachinesReaderIsReadByItsID covers a reader, whose report is a file of its
// artifact directory: the list, one file, the report and the prompt are all the laptop's,
// whatever this machine's own binding of the name has.
func TestAnotherMachinesReaderIsReadByItsID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, own := range []string{"none", "archived", "live"} {
		t.Run("own "+own, func(t *testing.T) {
			t.Parallel()
			st := storetest.New(t)
			seedArtifactRoundIn(t, st, "rev")
			writeFileAt(t, st.PromptPath("rev", 1), "the laptop's prompt\n", 0o644)
			if err := st.WithLock(func(tx *store.Tx) error { _, err := tx.SealRound("rev", 1); return err }); err != nil {
				t.Fatalf("SealRound: %v", err)
			}
			storetest.GiveAway(t, st, "rev", otherMachine, "laptop")
			if own != "none" {
				seedArtifactRoundIn(t, st, "rev")
				dir := st.ArtifactDir("rev", 1, "reviewer")
				writeFileAt(t, filepath.Join(dir, "findings.md"), "our own findings\n", 0o644)
				writeFileAt(t, filepath.Join(dir, "site", "index.html"), "our own page\n", 0o644)
				// The name a prompt had before, which this binding's path resolves to.
				writeFileAt(t, filepath.Join(st.Dir("rev"), "001-plan.md"), "our own prompt\n", 0o644)
			}
			if own == "archived" {
				if _, err := st.Archive("rev"); err != nil {
					t.Fatalf("Archive: %v", err)
				}
			}
			rt := Runtime{Store: st, Now: func() time.Time { return baseTime }}

			res, err := Show(ctx, rt, ShowOptions{Name: "laptop/rev", Section: ShowPrompt})
			if err != nil || res.Text != "the laptop's prompt\n" {
				t.Errorf("prompt = %q, %v, want the laptop's", res.Text, err)
			}
			res, err = Show(ctx, rt, ShowOptions{Name: "laptop/rev", Section: ShowArtifacts})
			if err != nil || len(res.Artifacts) != 2 || res.Artifacts[0].Rel != "findings.md" || res.Artifacts[0].Size == 0 {
				t.Errorf("artifacts = %+v, %v, want findings.md first of two", res.Artifacts, err)
			}
			if res.WrittenBy != "laptop" || res.Archived {
				t.Errorf("written by %q, archived %v, want laptop and not archived", res.WrittenBy, res.Archived)
			}
			res, err = Show(ctx, rt, ShowOptions{Name: "laptop/rev", Section: ShowArtifacts, ArtifactRel: "site/index.html"})
			if err != nil || res.Text != "<html>\n" {
				t.Errorf("one artifact = %q, %v, want the page", res.Text, err)
			}
			for _, section := range []ShowSection{ShowReport, ShowOutput} {
				res, err = Show(ctx, rt, ShowOptions{Name: "laptop/rev", Section: section})
				if err != nil || !strings.Contains(res.Text, "# the findings") {
					t.Errorf("%s = %q, %v, want the findings", section, res.Text, err)
				}
			}
		})
	}
}

// TestAnotherMachinesBindingLeavesItsNameFree pins that the name of a binding another
// machine writes is not taken here, and that the two never mix.
func TestAnotherMachinesBindingLeavesItsNameFree(t *testing.T) {
	ctx := context.Background()
	rt, theirs := laptopRuntime(t)
	if rep, err := Status(ctx, rt); err != nil || len(rep.Bindings) != 0 {
		t.Fatalf("Status = %+v, %v, want nothing listed", rep, err)
	}
	if _, err := rt.Store.Load("webshop"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Load = %v, want not found", err)
	}
	if _, err := Bind(ctx, rt, BindOptions{Name: "webshop", Candidate: testOpencodeRef, MasterMindID: testMasterMindName, CWD: "/repo2"}); err != nil {
		t.Fatalf("a fresh bind of the name: %v", err)
	}
	if row, ok, err := rt.DB.LiveBinding("", "webshop"); err != nil || !ok || row.ID == theirs {
		t.Errorf("LiveBinding = %s, %v, %v, want a binding of its own", row.ID, ok, err)
	}
	if log, err := rt.Store.ReadLog("webshop"); err != nil || store.HasKind(log, 1, store.DirToMasterMind, store.KindReport) {
		t.Errorf("ReadLog = %+v, %v, want none of the laptop's entries", log, err)
	}
	if res, err := Show(ctx, rt, ShowOptions{Name: "laptop/webshop", Section: ShowReport}); err != nil || !strings.Contains(res.Text, "the report of round 1") {
		t.Errorf("Show = %q, %v, want the laptop's report still", res.Text, err)
	}
}
