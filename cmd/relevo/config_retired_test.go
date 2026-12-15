package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
)

const retiredExport = `{"policy":{"max_switches":3},"repos":{"aaaa":{"gate":"make check","board_theme":"midnight"}},"themes":{"cockpit":{"bg":"#0f1115"}}}`

// seedRetiredRows gives a fresh machine the rows an install still holding the
// retired names has: the section, the marker its seed left, and a repos entry with
// the field set.
func seedRetiredRows(t *testing.T) {
	t.Helper()
	initRoot(t)
	d, err := openDBDirect(machineDBPath())
	if err != nil {
		t.Fatalf("openDBDirect: %v", err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Local().Tx(func(tx *db.Tx) error {
		if err := tx.ConfigPut("themes", []byte(`{"cockpit":{"bg":"#0f1115"}}`), time.Now().UTC()); err != nil {
			return err
		}
		if err := tx.ConfigPut("repos", []byte(`{"aaaa":{"gate":"make check","board_theme":"midnight"}}`), time.Now().UTC()); err != nil {
			return err
		}
		return tx.KVPut("board.themes.seeded.v1", []byte(`"seeded"`))
	}); err != nil {
		t.Fatalf("seed the rows: %v", err)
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
	if out := mustRun(t, "config", "export"); strings.Contains(out, "themes") || !strings.Contains(out, "make check") {
		t.Errorf("export = %s, want the repos section and no themes", out)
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
	if out := mustRun(t, "config", "import", file, "--json"); strings.Contains(out, "themes") || !strings.Contains(out, "policy") {
		t.Errorf("import = %s, want the sections it stored and no themes", out)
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
