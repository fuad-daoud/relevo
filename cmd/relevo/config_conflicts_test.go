package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/hlc"
	"github.com/fuad-daoud/relevo/internal/view"
)

// loses leaves an edit in the history that lost to one of a machine nobody knows the name
// of, and tells of it.
func loses(t *testing.T, key, value string) (rev int64) {
	t.Helper()
	rt, err := newRuntime()
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatalf("DB: %v", err)
	}
	// Every one is an edit of its own, and no two values here have one length.
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC).Add(time.Duration(len(value)) * time.Minute)
	if err := d.Tx(func(tx *db.Tx) error {
		if rev, err = config.Open(d).Doc().LoseIn(tx, key, json.RawMessage(value), "desk", "older"); err != nil {
			return err
		}
		return tx.ConflictAdd(db.Conflict{
			Key: key, LostRev: rev, At: at,
			Kept: entry.Edit{Stamp: hlc.At(at.Add(time.Hour)), Machine: "01TOWER"}, Lost: entry.Edit{Stamp: hlc.At(at), Machine: "01DESK"},
		})
	}); err != nil {
		t.Fatalf("lose %s: %v", key, err)
	}
	return rev
}

func output(t *testing.T, args ...string) string {
	t.Helper()
	stdout, stderr, err := captureOutput(t, func() error { return run(args) })
	if err != nil {
		t.Fatalf("%v: %v (stderr: %s)", args, err, stderr)
	}
	return string(stdout)
}

// TestConfigConflictsTellsAndRestores follows a conflict from `relevo status` to the command
// that brings the other edit back.
func TestConfigConflictsTellsAndRestores(t *testing.T) {
	initRoot(t)
	if got := output(t, "config", "conflicts"); got != "no setting conflicts\n" {
		t.Errorf("config conflicts = %q before there is one", got)
	}
	if got := output(t, "config", "conflicts", "--json"); strings.TrimSpace(got) != "[]" {
		t.Errorf("config conflicts --json = %q before there is one", got)
	}
	output(t, "config", "set", "servers", syncZenA)
	loses(t, "servers/zen", syncZenB)

	for range 2 { // telling of it here marks nothing
		got := output(t, "status")
		for _, want := range []string{"servers/zen", "01TOWER at ", "01DESK at ", "relevo config restore servers/zen --rev "} {
			if !strings.Contains(got, want) {
				t.Errorf("status has no %q:\n%s", want, got)
			}
		}
	}
	var list []view.SettingConflict
	if err := json.Unmarshal([]byte(output(t, "config", "conflicts", "--json")), &list); err != nil || len(list) != 1 {
		t.Fatalf("config conflicts --json = %+v, %v", list, err)
	}
	if got := output(t, "status"); strings.Contains(got, "servers/zen") {
		t.Errorf("status tells of a conflict that was seen:\n%s", got)
	}

	if got := output(t, strings.Fields(list[0].Restore)[1:]...); !strings.HasPrefix(got, "servers/zen is what it was at #") {
		t.Errorf("config restore = %q", got)
	}
	if got := output(t, "config", "get", "servers"); !strings.Contains(got, "https://zen:2222") {
		t.Errorf("the servers are %s, want the edit that had lost", got)
	}
	again := output(t, append(strings.Fields(list[0].Restore)[1:], "--json")...)
	var doc ConfigRestoreDoc
	if err := json.Unmarshal([]byte(again), &doc); err != nil || doc.Setting != "servers/zen" || doc.Rev != list[0].Rev || doc.Version == 0 {
		t.Errorf("config restore --json = %s, %v", again, err)
	}
	if got := output(t, strings.Fields(list[0].Restore)[1:]...); !strings.HasPrefix(got, "servers/zen is already what it was at #") {
		t.Errorf("config restore of what is there = %q", got)
	}
}

// TestConfigRestoreWritesTheFilesOfAnAgent pins that an agent comes back with its file, and
// that one a person put in its place is named and kept.
func TestConfigRestoreWritesTheFilesOfAnAgent(t *testing.T) {
	home, _ := initRoot(t)
	agent := func(body string) string {
		return `{"shape":"writer","native":{"claude":{"agent":"my-agent"}},"files":{"claude":"` + base64.StdEncoding.EncodeToString([]byte(body)) + `"}}`
	}
	path := filepath.Join(home, ".claude", "agents", "my-agent.md")
	output(t, "config", "restore", "agents/my-agent", "--rev", strconv.FormatInt(loses(t, "agents/my-agent", agent("hello")), 10))
	if body, err := os.ReadFile(path); err != nil || string(body) != "hello" {
		t.Errorf("the file is %q, %v", body, err)
	}
	if err := os.WriteFile(path, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	rev := loses(t, "agents/my-agent", agent("hello once more"))
	_, stderr, err := captureOutput(t, func() error {
		return run([]string{"config", "restore", "agents/my-agent", "--rev", strconv.FormatInt(rev, 10)})
	})
	if err != nil || !strings.Contains(string(stderr), path+" was edited here and stays") {
		t.Errorf("config restore over an edited file: %v, stderr %q", err, stderr)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "mine" {
		t.Errorf("the edited file is %q, %v", body, err)
	}
}

// TestConfigRestoreRefusals pins the code of each.
func TestConfigRestoreRefusals(t *testing.T) {
	initRoot(t)
	output(t, "config", "set", "servers", syncZenA)
	for _, c := range []struct {
		args string
		code errorCode
		next string
	}{
		{"config restore", codeUsage, "relevo help"},
		{"config restore servers/zen", codeUsage, "relevo help"},
		{"config conflicts now", codeUsage, "relevo help"},
		{"config restore servers/zen --rev 99", codeRevisionNotFound, "relevo config log"},
		{"config restore weather/x --rev 1", codeConfigInvalid, ""},
	} {
		_ = requireCLIError(t, run(strings.Fields(c.args)), c.code, c.next)
	}
}
