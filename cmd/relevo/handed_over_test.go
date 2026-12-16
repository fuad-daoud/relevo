package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
)

// seedGivenAway stores one binding with a closed round, its report and one
// artifact, whose writer is another machine.
func seedGivenAway(t *testing.T, root, name string) {
	t.Helper()
	st := store.New(root)
	defer func() { _ = st.Close() }()
	if err := st.Save(store.Binding{Name: name, CWD: filepath.Join(root, "w"), Round: 1, State: store.StateActive}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	for _, e := range []store.LogEntry{
		{Round: 1, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true},
		{Round: 1, Direction: store.DirToMasterMind, Kind: store.KindReport, Confirmed: true},
	} {
		if err := st.AppendLog(name, e); err != nil {
			t.Fatalf("AppendLog: %v", err)
		}
	}
	for path, body := range map[string]string{
		st.ReportPath(name, 1): "the report of round 1\n",
		filepath.Join(st.ArtifactDir(name, 1, "builder"), "site", "index.html"): "the page of round 1\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("make the directory of %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	if err := st.WithLock(func(tx *store.Tx) error { _, err := tx.SealRound(name, 1); return err }); err != nil {
		t.Fatalf("SealRound: %v", err)
	}
	d, err := st.DB()
	if err != nil {
		t.Fatalf("DB: %v", err)
	}
	if err := d.Tx(func(tx *db.Tx) error {
		roots, _, err := tx.LiveRoots("", name)
		if err != nil {
			return err
		}
		if err := tx.SetRootWriter("binding_record", roots.RecordID, "workshop-id"); err != nil {
			return err
		}
		return tx.RecordBindingLeft(db.BindingLeft{RootID: roots.RecordID, Name: name, ToWriter: "workshop-id", Kind: db.LeftHandover, At: time.Now()})
	}); err != nil {
		t.Fatalf("give %s away: %v", name, err)
	}
}

// refuseLiveOnlyVerbs pins that the verbs answered from a live binding alone
// say where the binding is, as a refusal a script can tell from a failure, and
// that the verb's help entry lists that code.
func refuseLiveOnlyVerbs(t *testing.T, name string) {
	t.Helper()
	for _, args := range [][]string{
		{"show", name, "--diff"},
		{"show", name, "--drift"},
		{"show", name, "--log"},
		{"stop", name},
		{"wait", "--name", name, "--timeout", "1s"},
		{"wait", "--any", name, "--timeout", "1s"},
	} {
		_, _, err := captureOutput(t, func() error { return run(args) })
		if ce := requireCLIError(t, err, codeRefused, ""); !strings.Contains(ce.Error(), "workshop-id") {
			t.Errorf("%v = %v, want workshop-id named", args, err)
		}
		if !slices.ContainsFunc(registry, func(e verbEntry) bool {
			return e.Name == args[0] && slices.Contains(e.Errors, string(codeRefused))
		}) {
			t.Errorf("the help entry of %s does not list %s", args[0], codeRefused)
		}
	}
}

// TestAGivenAwayBindingFromTheCommandLine walks the verbs a person runs on a
// binding another machine writes: it lists, its report prints, and done and
// unbind both close it and say who writes it.
func TestAGivenAwayBindingFromTheCommandLine(t *testing.T) {
	for _, verb := range []string{"done", "unbind"} {
		t.Run(verb, func(t *testing.T) {
			seedGivenAway(t, verbHome(t), "webshop")
			for _, step := range []struct {
				args []string
				want string
			}{
				{[]string{"status"}, "webshop · handed over to workshop-id"},
				{[]string{"show", "webshop", "--report"}, "the report of round 1"},
				{[]string{"show", "webshop", "--artifacts"}, "site/index.html"},
				{[]string{"show", "webshop", "--artifact", "site/index.html"}, "the page of round 1"},
				{[]string{verb, "webshop", "--json"}, `"written_by":"workshop-id"`},
				{[]string{"show", "webshop", "--report"}, "the report of round 1"},
				{[]string{"show", "webshop", "--artifacts"}, "site/index.html"},
				{[]string{"show", "webshop", "--artifact", "site/index.html"}, "the page of round 1"},
			} {
				refuseLiveOnlyVerbs(t, "webshop")
				out, header, err := captureOutput(t, func() error { return run(step.args) })
				if text := strings.ReplaceAll(string(out), `": "`, `":"`); err != nil || !strings.Contains(text, step.want) {
					t.Errorf("%v = %q, %v, want %q", step.args, out, err, step.want)
				}
				if step.args[0] == "show" && !strings.HasSuffix(strings.TrimSpace(string(header)), " · written by workshop-id") {
					t.Errorf("%v header = %q, want the writing machine and no archive date", step.args, header)
				}
			}
			out, _, err := captureOutput(t, func() error { return run([]string{"status"}) })
			if err != nil || strings.Contains(string(out), "webshop") {
				t.Errorf("status after %s = %q, %v, want webshop gone", verb, out, err)
			}
			_, _, err = captureOutput(t, func() error { return run([]string{verb, "webshop"}) })
			_ = requireCLIError(t, err, codeRefused, "")
		})
	}
}
