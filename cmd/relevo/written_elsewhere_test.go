package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
	raw, err := db.OpenRaw(st.DBPath())
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.Exec(`UPDATE binding_record SET writer = 'workshop-id' WHERE name = ?`, name); err != nil {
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

// TestABindingAnotherMachineWritesFromTheCommandLine walks the verbs a person runs on
// one: it is not listed, its report and artifacts print, and done and unbind are
// refused in words.
func TestABindingAnotherMachineWritesFromTheCommandLine(t *testing.T) {
	seedGivenAway(t, verbHome(t), "webshop")
	for _, verb := range []string{"done", "unbind"} {
		_, _, err := captureOutput(t, func() error { return run([]string{verb, "webshop"}) })
		if cerr := requireCLIError(t, err, codeRefused, ""); !strings.Contains(cerr.Error(), "belongs to workshop-id") {
			t.Errorf("%s = %v, want the machine that writes it named", verb, cerr)
		}
	}
	out, _, err := captureOutput(t, func() error { return run([]string{"status"}) })
	if err != nil || strings.Contains(string(out), "webshop") {
		t.Errorf("status = %q, %v, want webshop left out", out, err)
	}
	refuseLiveOnlyVerbs(t, "webshop")
	for _, step := range []struct {
		args []string
		want string
	}{
		{[]string{"--report"}, "the report of round 1"},
		{[]string{"--artifacts"}, "site/index.html"},
		{[]string{"--artifact", "site/index.html"}, "the page of round 1"},
	} {
		out, header, err := captureOutput(t, func() error { return run(append([]string{"show", "webshop"}, step.args...)) })
		if err != nil || !strings.Contains(string(out), step.want) {
			t.Errorf("show %v = %q, %v, want %q", step.args, out, err, step.want)
		}
		if !strings.HasSuffix(strings.TrimSpace(string(header)), " · written by workshop-id") {
			t.Errorf("show %v header = %q, want the writing machine and no archive date", step.args, header)
		}
	}
}
