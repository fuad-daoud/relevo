package main

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/delivery"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/view"
)

// TestAPairedMachineKeepsItsKeyAndTellsWhenItIsGone pins the refusal of the two commands that
// would replace the key, and that a key which was deleted by hand is told like an old copy.
func TestAPairedMachineKeepsItsKeyAndTellsWhenItIsGone(t *testing.T) {
	fx := seedStatusFixture(t)
	t.Setenv("RELEVO_MASTERMIND", fx.mastermindID)
	rt, err := newRuntime()
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatalf("DB: %v", err)
	}
	other, err := keys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Tx(func(tx *db.Tx) error {
		return tx.MachinePair(time.Now(), "01TOWER", "tower", keys.MarshalPublic(other.Public, ""))
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := keys.MarshalPrivate(other)
	if err != nil {
		t.Fatal(err)
	}
	_, _, set := runWithStdin(t, string(raw), "config", "secret", "set", "client.key")
	for name, err := range map[string]error{"set": set, "rm": run([]string{"config", "secret", "rm", "client.key"})} {
		if got := requireCLIError(t, err, codeRefused, ""); !strings.Contains(got.message, "relevo machine renew") {
			t.Errorf("%s: message %q, want what to do", name, got.message)
		}
	}
	told := func(want int) {
		t.Helper()
		for _, args := range [][]string{{"status"}, {"status", "--line"}, {"doctor"}} {
			stdout, _, _ := captureOutput(t, func() error { return run(args) }) // doctor fails for this machine's harnesses
			if got := strings.Count(string(stdout), view.OldCopy); got != want {
				t.Errorf("%v says it %d times, want %d:\n%s", args, got, want, stdout)
			}
		}
	}
	told(0)
	if err := (db.SecretStore{DB: d}).SecretDelete(db.ClientKey); err != nil {
		t.Fatal(err)
	}
	told(1)
}

// TestTheStatusLineTellsOfConflictsWhateverHoldsThePush pins the line of the settings that two
// machines edited, with the rows and while a mod shows those itself.
func TestTheStatusLineTellsOfConflictsWhateverHoldsThePush(t *testing.T) {
	fx := seedStatusFixture(t)
	t.Setenv("RELEVO_MASTERMIND", fx.mastermindID)
	output(t, "config", "set", "servers", syncZenA)
	loses(t, "servers/zen", syncZenB)
	want := view.MachineLines(view.Report{SettingConflicts: make([]view.SettingConflict, 1)})
	if want == "" || !strings.Contains(output(t, "status", "--line"), want) {
		t.Errorf("the status line has no %q", want)
	}
	rt, err := newRuntime()
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}
	now := time.Now()
	if err := rt.Channels.Write(delivery.Claim{MasterMind: fx.mastermindID, PID: os.Getpid(), StartedAt: now, SeenAt: now.Add(time.Hour)}, now); err != nil {
		t.Fatalf("Write claim: %v", err)
	}
	if got := output(t, "status", "--line"); !strings.Contains(got, want) {
		t.Errorf("while a mod holds the push the status line has no %q:\n%s", want, got)
	}
}

// TestAConflictThatCannotBeReadHidesNothingElse damages one of two conflicts. Status and its line
// show the bindings and the other conflict, `relevo config conflicts` shows that one and fails,
// and doctor says why.
func TestAConflictThatCannotBeReadHidesNothingElse(t *testing.T) {
	fx := seedStatusFixture(t)
	t.Setenv("RELEVO_MASTERMIND", fx.mastermindID)
	output(t, "config", "set", "servers", syncZenA)
	rows := output(t, "status", "--json")
	loses(t, "servers/zen", syncZenB)
	loses(t, "servers/old", syncZenA)
	rt, err := newRuntime()
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatalf("DB: %v", err)
	}
	raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
	if res, err := raw.Exec(`UPDATE setting_conflict SET at = 'yesterday' WHERE key = 'servers/old'`); err != nil {
		t.Fatal(err)
	} else if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("damaged %d rows, %v", n, err)
	}
	if got := output(t, "status"); !strings.Contains(got, "servers/zen") || strings.Contains(got, "servers/old") {
		t.Errorf("status does not tell of the one conflict that can be read:\n%s", got)
	}
	var before, after struct{ Bindings []json.RawMessage }
	if err := errors.Join(json.Unmarshal([]byte(rows), &before), json.Unmarshal([]byte(output(t, "status", "--json")), &after)); err != nil ||
		len(before.Bindings) == 0 || len(after.Bindings) != len(before.Bindings) {
		t.Errorf("status has %d bindings, %v, want %d", len(after.Bindings), err, len(before.Bindings))
	}
	output(t, "status", "--line")
	stdout, _, _ := captureOutput(t, func() error { return run([]string{"doctor"}) })
	if !strings.Contains(string(stdout), "a setting conflict cannot be read") {
		t.Errorf("doctor says nothing of it:\n%s", stdout)
	}
	stdout, _, err = captureOutput(t, func() error { return run([]string{"config", "conflicts"}) })
	if _ = requireCLIError(t, err, codeInternal, ""); !strings.Contains(string(stdout), "servers/zen") {
		t.Errorf("config conflicts does not list the other one:\n%s", stdout)
	}
	if _, err := raw.Exec(`DELETE FROM setting_conflict WHERE key = 'servers/zen'`); err != nil {
		t.Fatal(err)
	}
	_ = requireCLIError(t, run([]string{"config", "conflicts"}), codeInternal, "")
}

// TestDataThatIsAnOldCopyIsToldEverywhere pins the one sentence of status, the status line and
// doctor, once in each, and that it is gone with the note. A note that cannot be read is told of
// by doctor alone, and takes nothing from the others.
func TestDataThatIsAnOldCopyIsToldEverywhere(t *testing.T) {
	fx := seedStatusFixture(t)
	t.Setenv("RELEVO_MASTERMIND", fx.mastermindID)
	rt, err := newRuntime()
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatalf("DB: %v", err)
	}
	says := func(want int, inJSON bool) {
		t.Helper()
		for _, args := range [][]string{{"status"}, {"status", "--line"}, {"doctor"}} {
			// The verdict of doctor is about this machine's harnesses.
			stdout, stderr, err := captureOutput(t, func() error { return run(args) })
			if args[0] != "doctor" && (err != nil || len(stderr) > 0) {
				t.Errorf("%v: %v (stderr: %s)", args, err, stderr)
			}
			if got := strings.Count(string(stdout), view.OldCopy); got != want {
				t.Errorf("%v says it %d times, want %d:\n%s", args, got, want, stdout)
			}
		}
		for _, args := range [][]string{{"status", "--json"}, {"status", "--line", "--json"}} {
			if got := strings.Contains(strings.ReplaceAll(output(t, args...), " ", ""), `"old_copy":true`); got != inJSON {
				t.Errorf("%v has old_copy %t, want %t", args, got, inJSON)
			}
		}
	}
	says(0, false)
	if err := d.NoteSync(func(n *db.SyncNotes) { n.OldCopy = &entry.Head{List: "01A", Machine: d.Machine(), Number: 9} }); err != nil {
		t.Fatal(err)
	}
	says(1, true)

	// A mod that holds the push shows the rows itself, and knows nothing of this.
	now := time.Now()
	if err := rt.Channels.Write(delivery.Claim{MasterMind: fx.mastermindID, PID: os.Getpid(), StartedAt: now, SeenAt: now.Add(time.Hour)}, now); err != nil {
		t.Fatalf("Write claim: %v", err)
	}
	says(1, true)

	if err := d.KVPut("sync.notes", []byte("[]")); err != nil {
		t.Fatal(err)
	}
	says(0, false)
	stdout, _, _ := captureOutput(t, func() error { return run([]string{"doctor"}) })
	if !strings.Contains(string(stdout), "whether this data is an old copy cannot be read") {
		t.Errorf("doctor says nothing of a note that cannot be read:\n%s", stdout)
	}
	if err := d.KVPut("sync.notes", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	says(0, false)
}
