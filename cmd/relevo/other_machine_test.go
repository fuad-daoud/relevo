package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// seedLaptopsBinding stores one binding with a closed round, its report and one
// artifact, that the laptop writes.
func seedLaptopsBinding(t *testing.T, root, name string) {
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
	storetest.GiveAway(t, st, name, "01LAPTOP", "laptop")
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
		if ce := requireCLIError(t, err, codeRefused, ""); !strings.Contains(ce.Error(), "laptop") {
			t.Errorf("%v = %v, want laptop named", args, err)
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
	seedLaptopsBinding(t, verbHome(t), "webshop")
	const name = "laptop/webshop"
	for _, verb := range []string{"done", "unbind"} {
		_, _, err := captureOutput(t, func() error { return run([]string{verb, name}) })
		if cerr := requireCLIError(t, err, codeRefused, ""); !strings.Contains(cerr.Error(), "belongs to laptop") {
			t.Errorf("%s = %v, want the machine that writes it named", verb, cerr)
		}
	}
	out, _, err := captureOutput(t, func() error { return run([]string{"status"}) })
	if err != nil || strings.Contains(string(out), "webshop") {
		t.Errorf("status = %q, %v, want webshop left out", out, err)
	}
	refuseLiveOnlyVerbs(t, name)
	for _, step := range []struct {
		args []string
		want string
	}{
		{[]string{"--report"}, "the report of round 1"},
		{[]string{"--artifacts"}, "site/index.html"},
		{[]string{"--artifact", "site/index.html"}, "the page of round 1"},
	} {
		out, header, err := captureOutput(t, func() error { return run(append([]string{"show", name}, step.args...)) })
		if err != nil || !strings.Contains(string(out), step.want) {
			t.Errorf("show %v = %q, %v, want %q", step.args, out, err, step.want)
		}
		if !strings.HasSuffix(strings.TrimSpace(string(header)), " · written by laptop") {
			t.Errorf("show %v header = %q, want the writing machine and no archive date", step.args, header)
		}
	}
}

// TestAFileThatDidNotComeYetIsNotDamaged reads a round of another machine of which the rows
// are here and the files are not.
func TestAFileThatDidNotComeYetIsNotDamaged(t *testing.T) {
	root := verbHome(t)
	seedLaptopsBinding(t, root, "webshop")
	files := db.FilesDir(filepath.Join(root, ".stores"))
	if err := os.RemoveAll(files); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--report"}, {"--artifact", "site/index.html"}} {
		_, _, err := captureOutput(t, func() error { return run(append([]string{"show", "laptop/webshop"}, args...)) })
		if cerr := requireCLIError(t, err, codeNotAvailable, ""); !strings.Contains(cerr.Error(), "not here yet") {
			t.Errorf("show %v = %v, want that it is not here yet", args, cerr)
		}
	}
	if out, _, err := captureOutput(t, func() error { return run([]string{"show", "laptop/webshop", "--artifacts"}) }); err != nil || !strings.Contains(string(out), "site/index.html") {
		t.Errorf("show --artifacts = %q, %v, want the list of them all the same", out, err)
	}
}
