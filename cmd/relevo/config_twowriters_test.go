package main

import (
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
)

// otherWriter stands for a second command on this machine: it holds the turn to
// write while the command under test starts, reads the settings and comes to its
// own write, and leaves its edit for that one to meet. The command waits for the
// turn and for nothing else, so it has read what was there before the edit.
func otherWriter(t *testing.T, d *db.DB, edit func(*db.Tx) error, args ...string) {
	t.Helper()
	done := make(chan error, 1)
	if err := d.Tx(func(tx *db.Tx) error {
		go func() { done <- run(args) }()
		time.Sleep(time.Second)
		return edit(tx)
	}); err != nil {
		t.Fatalf("the other writer: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("%v: %v", args, err)
	}
}

// TestACommandKeepsWhatAnotherChangedMeanwhile runs each verb that reads a section
// and writes it back beside an edit of another item.
func TestACommandKeepsWhatAnotherChangedMeanwhile(t *testing.T) {
	const a, b, c = `{"url":"https://a:1","fingerprint":"sha256:aa"}`, `{"url":"https://b:1","fingerprint":"sha256:bb"}`, `{"url":"https://c:1","fingerprint":"sha256:cc"}`
	servers := []string{"config", "set", "servers", `{"a":` + a + `,"c":` + c + `}`}
	otherServer := db.Setting{Key: "servers/b", Value: []byte(b)}
	gate := []string{"config", "repo", "set", "gate", "make check"}
	otherRepo := db.Setting{Key: "repos/bbbbbbbb", Value: []byte(`{"gate":"the other"}`)}
	for name, tc := range map[string]struct {
		seed, args []string
		other      db.Setting
		want, gone string
	}{
		"config set":        {servers, []string{"config", "set", "servers.a.url", "https://a:2"}, otherServer, "https://a:2", "https://a:1"},
		"config unset":      {servers, []string{"config", "unset", "servers.c"}, otherServer, "https://a:1", "https://c:1"},
		"config edit":       {servers, []string{"config", "edit"}, otherServer, "https://a:2", "https://a:1"},
		"config server rm":  {servers, []string{"config", "server", "rm", "c"}, otherServer, "https://a:1", "https://c:1"},
		"config repo set":   {gate, []string{"config", "repo", "set", "gate", "make lint"}, otherRepo, "make lint", "make check"},
		"config repo unset": {gate, []string{"config", "repo", "unset", "gate"}, otherRepo, "the other", "make check"},
	} {
		t.Run(name, func(t *testing.T) {
			initRoot(t)
			chdirRepo(t, gitRepoWithACommit(t))
			t.Setenv("VISUAL", "")
			t.Setenv("EDITOR", writeEditor(t, `sed -i.old 's|https://a:1|https://a:2|' "$1"`))
			mustRun(t, tc.seed...)
			d, err := openDBDirect(machineRoot())
			if err != nil {
				t.Fatalf("openDBDirect: %v", err)
			}
			defer func() { _ = d.Close() }()
			otherWriter(t, d, func(tx *db.Tx) error {
				if err := tx.SettingPut(tc.other); err != nil {
					return err
				}
				return tx.ConfigVersionBump()
			}, tc.args...)

			sec, _, _ := strings.Cut(tc.other.Key, "/")
			body, _, err := config.Open(d).Body(config.Section(sec))
			if err != nil {
				t.Fatalf("Body: %v", err)
			}
			if !strings.Contains(string(body), strings.Trim(string(tc.other.Value), "{}")) {
				t.Errorf("%s = %s, want the other command's edit in it", sec, body)
			}
			if !strings.Contains(string(body), tc.want) || strings.Contains(string(body), tc.gone) {
				t.Errorf("%s = %s, want %q in it and %q gone", sec, body, tc.want, tc.gone)
			}
		})
	}
}
