package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
)

const retiredExport = `{"policy":{"max_switches":3},"repos":{"aaaa":{"gate":"make check","board_theme":"midnight"}},"themes":{"cockpit":{"bg":"#0f1115"}},"hooks":{"state_changed":[["/opt/ring.sh"]]}}`

// seedRetiredRows gives a fresh machine the rows an install still holding the
// retired names has: the section, the marker its seed left, and a repos entry with
// the field set.
func seedRetiredRows(t *testing.T) {
	t.Helper()
	initRoot(t)
	d, err := openDBDirect(machineRoot())
	if err != nil {
		t.Fatalf("openDBDirect: %v", err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Tx(func(tx *db.Tx) error {
		if err := tx.ConfigPut("themes", []byte(`{"cockpit":{"bg":"#0f1115"}}`), time.Now().UTC()); err != nil {
			return err
		}
		if err := tx.ConfigPut("hooks", []byte(`{"state_changed":[["/opt/ring.sh"]]}`), time.Now().UTC()); err != nil {
			return err
		}
		if err := tx.ConfigPut("repos", []byte(`{"aaaa":{"gate":"make check","board_theme":"midnight"}}`), time.Now().UTC()); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed the rows: %v", err)
	}
	if err := d.KVPut("board.themes.seeded.v1", []byte(`"seeded"`)); err != nil {
		t.Fatalf("seed the marker: %v", err)
	}
}

func mustRun(t *testing.T, args ...string) string {
	t.Helper()
	stdout, stderr, err := captureOutput(t, func() error { return run(args) })
	if err != nil {
		t.Fatalf("%v: %v (stderr: %s)", args, err, stderr)
	}
	return string(stdout)
}

// TestConfigVerbsOverRetiredRows pins the config verbs on an install that holds
// the retired names: they read, export, import an older export, log and roll back,
// and the section shows in none of their documents.
func TestConfigVerbsOverRetiredRows(t *testing.T) {
	seedRetiredRows(t)

	mustRun(t, "config")
	if out := mustRun(t, "config", "export"); strings.Contains(out, "themes") || strings.Contains(out, "hooks") || !strings.Contains(out, "make check") {
		t.Errorf("export = %s, want the repos section and no retired one", out)
	}
	_, _, err := captureOutput(t, func() error { return run([]string{"config", "get", "themes"}) })
	_ = requireCLIError(t, err, codeConfigPathNotSet, "")
	if out := mustRun(t, "config", "repo", "list"); !strings.Contains(out, "gate make check") || strings.Contains(out, "midnight") {
		t.Errorf("repo list = %q, want the gate and no board_theme", out)
	}

	file := filepath.Join(t.TempDir(), "export.json")
	if err := os.WriteFile(file, []byte(retiredExport), 0o600); err != nil {
		t.Fatalf("write the export: %v", err)
	}
	if out := mustRun(t, "config", "import", file, "--json"); strings.Contains(out, "themes") || strings.Contains(out, "hooks") || !strings.Contains(out, "policy") {
		t.Errorf("import = %s, want the sections it stored and no retired one", out)
	}
	if got := storedConfig(t).Policy.MaxSwitches; got == nil || *got != 3 {
		t.Errorf("max_switches = %v, want the imported 3", got)
	}

	mustRun(t, "config", "set", "policy.max_switches", "4")
	mustRun(t, "config", "log")
	mustRun(t, "config", "rollback", "2", "--yes")
	if got := storedConfig(t).Policy.MaxSwitches; got == nil || *got != 3 {
		t.Errorf("max_switches = %v after the rollback, want 3", got)
	}
}

// TestConfigEditTakesRetiredNames pins that a pasted older export saves from the
// editor rather than reopening it.
func TestConfigEditTakesRetiredNames(t *testing.T) {
	initRoot(t)
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", writeEditor(t, `printf '%s' '`+retiredExport+`' > "$1"`))

	mustRun(t, "config", "edit")
	if got, want := storedConfig(t).Repos["aaaa"], (config.RepoEntry{Gate: "make check"}); got != want {
		t.Errorf("entry = %+v, want %+v", got, want)
	}
}

// TestRetiredPolicyKeyIsRefusedAndRemovable pins the policy's retired key: no
// set reaches it, stored or not, a write beside it lands, and unset takes it out.
func TestRetiredPolicyKeyIsRefusedAndRemovable(t *testing.T) {
	initRoot(t)
	refused := func() {
		t.Helper()
		_, _, err := captureOutput(t, func() error { return run([]string{"config", "set", "policy.notify.webhooks", `[]`}) })
		if ce := requireCLIError(t, err, codeConfigInvalid, ""); !strings.Contains(ce.message, "policy.notify.webhooks: unknown field") {
			t.Errorf("message = %q, want the field refused by name", ce.message)
		}
	}
	refused()

	file := filepath.Join(t.TempDir(), "export.json")
	body := `{"policy":{"max_switches":3,"notify":{"webhooks":[{"url":"https://example.com/x"}]}}}`
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatalf("write the export: %v", err)
	}
	mustRun(t, "config", "import", file)
	refused()

	mustRun(t, "config", "set", "policy.max_switches", "4")
	if out := mustRun(t, "config", "get", "policy"); !strings.Contains(out, "notify") {
		t.Errorf("policy = %s, want the key left where it was stored", out)
	}
	mustRun(t, "config", "unset", "policy.notify")
	if out := mustRun(t, "config", "get", "policy"); strings.Contains(out, "notify") || !strings.Contains(out, "4") {
		t.Errorf("policy = %s, want the key gone and the rest kept", out)
	}
}

// TestRetiredNamesAreRefusedByName pins the other side: a write that names one is
// told it is unknown, and an edit of a neighbouring field in an entry holding one
// still lands.
func TestRetiredNamesAreRefusedByName(t *testing.T) {
	seedRetiredRows(t)
	chdirRepo(t, gitRepoWithACommit(t))

	for _, tc := range []struct {
		args []string
		code errorCode
		want string
	}{
		{[]string{"config", "set", "themes", `{}`}, codeConfigInvalid, "themes: unknown section"},
		{[]string{"config", "set", "themes.cockpit", `{}`}, codeConfigInvalid, "themes.cockpit: unknown section"},
		{[]string{"config", "unset", "themes"}, codeConfigInvalid, "themes: unknown section"},
		{[]string{"config", "set", "hooks.state_changed", `[["/opt/ring.sh"]]`}, codeConfigInvalid, "hooks.state_changed: unknown section"},
		{[]string{"config", "repo", "set", "board_theme", "midnight"}, codeUsage, `unknown key "board_theme"`},
		{[]string{"config", "repo", "unset", "board_theme"}, codeUsage, `unknown key "board_theme"`},
		{[]string{"config", "set", "repos.bbbb.board_theme", "midnight"}, codeConfigInvalid, "repos.bbbb.board_theme: unknown field"},
		{[]string{"config", "set", "repos.aaaa.board_theme", "plain"}, codeConfigInvalid, "repos.aaaa.board_theme: unknown field"},
		{[]string{"config", "set", "repos.bbbb", `{"board_theme":"midnight"}`}, codeConfigInvalid, "repos.bbbb.board_theme: unknown field"},
	} {
		_, _, err := captureOutput(t, func() error { return run(tc.args) })
		if ce := requireCLIError(t, err, tc.code, ""); !strings.Contains(ce.message, tc.want) {
			t.Errorf("%v: message = %q, want it to contain %q", tc.args, ce.message, tc.want)
		}
	}

	// What get prints, set takes back.
	mustRun(t, "config", "set", "repos", mustRun(t, "config", "get", "repos"))
	mustRun(t, "config", "set", "repos.aaaa.gate", "make test")
	if got, want := storedConfig(t).Repos["aaaa"], (config.RepoEntry{Gate: "make test"}); got != want {
		t.Errorf("entry = %+v, want %+v", got, want)
	}
}

// TestDoctorNamesTheRetiredSettings pins that doctor's report carries both
// rows: the notifications nobody posts, and the isolation a server refuses on.
func TestDoctorNamesTheRetiredSettings(t *testing.T) {
	docsEnv(t)
	file := filepath.Join(t.TempDir(), "export.json")
	body := `{"policy":{"notify":{"webhooks":[{"url":"https://example.com/x"}]},"serve":{"isolation":"user"}}}`
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "config", "import", file)
	mustRun(t, "serve", "init")

	// doctor exits 1 on a failing row, which the isolation row is.
	stdout, _, err := captureOutput(t, func() error { return run([]string{"doctor", "--json"}) })
	var ec exitCodeErr
	if !errors.As(err, &ec) || ec.code != 1 {
		t.Fatalf("doctor --json: %v, want the failing-checks exit 1", err)
	}
	var doc DoctorDoc
	if err := json.Unmarshal(stdout, &doc); err != nil {
		t.Fatal(err)
	}
	fixes := map[string]string{}
	for _, c := range doc.Checks {
		fixes[c.Group+"/"+c.Name] = c.Severity + " " + c.Fix
	}
	if got := fixes["/hooks"]; got != "warn relevo config unset policy.notify" {
		t.Errorf("hooks row = %q, want a warning with the command that clears it", got)
	}
	if got := fixes["serve/isolation"]; got != "FAIL relevo config unset policy.serve.isolation" {
		t.Errorf("isolation row = %q, want a failure with the command that clears it", got)
	}
}
