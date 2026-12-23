package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/convert"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// renewable is a machine with one binding and a server in its settings, whose stores nobody
// in this process has open. seed can add to them.
func renewable(t *testing.T, seed func(root string, d *db.DB)) (root string, was installation.Installation) {
	t.Helper()
	machineAt{t: t, home: t.TempDir()}.use()
	root = machineRoot()
	d, err := openDBDirect(root)
	if err != nil {
		t.Fatal(err)
	}
	servers, err := json.Marshal(map[string]remote.ServerEntry{"zen": {URL: "https://zen.example:7777", CA: "system"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = config.Open(d).PutDoc(config.Doc{config.Servers: servers})
	if err := errors.Join(err, store.NewShared(root, "", d).Save(store.Binding{
		Name: "api", CWD: t.TempDir(), State: store.StateActive, Round: 1, CreatedAt: time.Now(),
	})); err != nil {
		t.Fatal(err)
	}
	if seed != nil {
		seed(root, d)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	was, _, err = installation.Read(root)
	if err != nil {
		t.Fatal(err)
	}
	return root, was
}

func isOldCopy(t *testing.T) func(string, *db.DB) {
	return func(_ string, d *db.DB) {
		t.Helper()
		if err := d.NoteSync(func(n *db.SyncNotes) { n.OldCopy = &entry.Head{List: "01A", Machine: d.Machine(), Number: 9} }); err != nil {
			t.Fatal(err)
		}
	}
}

func machineNow(t *testing.T, root string) string {
	t.Helper()
	is, _, err := installation.Read(root)
	if err != nil {
		t.Fatal(err)
	}
	return is.ID
}

// TestMachineRenewTellsWhatIsNext renews an old copy, and says how to pair the new machine and
// what to run on each server, once.
func TestMachineRenewTellsWhatIsNext(t *testing.T) {
	root, was := renewable(t, isOldCopy(t))
	out := output(t, "machine", "renew", "--json")
	var doc MachineRenewDoc
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("%v in %s", err, out)
	}
	if doc.ID != machineNow(t, root) || doc.ID == was.ID || doc.OldID != was.ID || doc.Bindings != 1 || doc.IfOldIsGone.Remove != "relevo machine remove "+was.ID {
		t.Errorf("doc = %+v, and the machine was %s", doc, was.ID)
	}
	if _, err := os.Stat(db.SharedPath(doc.Folder)); err != nil {
		t.Errorf("the old stores: %v", err)
	}
	gone := doc.IfOldIsGone.Servers
	if len(doc.Enroll) != 1 || len(gone) != 2 {
		t.Fatalf("enroll = %+v and if the old one is gone %+v, want one and two commands", doc.Enroll, gone)
	}
	revoked := strings.TrimPrefix(gone[0].Command, "relevo serve revoke ")
	enrolled := strings.Split(doc.Enroll[0].Command, `"`)
	if want := "relevo serve reassign " + revoked + " " + clientOf(enrolled[1]); gone[1] != (MachineServerCommand{Server: "zen", Command: want}) ||
		revoked == "" || revoked == clientOf(enrolled[1]) || !strings.HasPrefix(doc.Enroll[0].Command, "relevo serve enroll --label "+was.Label+" --key ") {
		t.Errorf("enroll = %+v and if the old one is gone %+v", doc.Enroll, gone)
	}
	_, _, err := captureOutput(t, func() error { return run([]string{"machine", "renew"}) })
	_ = requireCLIError(t, err, codeRefused, "relevo machine renew --yes")
}

// TestAMachineWithoutItsKeyIsRenewed is one that was paired, whose key nothing replaces. It
// needs no --yes.
func TestAMachineWithoutItsKeyIsRenewed(t *testing.T) {
	root, was := renewable(t, func(_ string, d *db.DB) {
		tower, err := keys.Generate()
		if err != nil {
			t.Fatal(err)
		}
		_, err = changes.Open(d, time.Now())
		if err := errors.Join(err, d.Tx(func(tx *db.Tx) error {
			return tx.MachinePair(time.Now(), "01TOWER", "tower", keys.MarshalPublic(tower.Public, ""))
		}), db.SecretStore{DB: d}.SecretDelete(db.ClientKey)); err != nil {
			t.Fatal(err)
		}
	})
	var doc MachineRenewDoc
	if err := json.Unmarshal([]byte(output(t, "machine", "renew", "--json")), &doc); err != nil {
		t.Fatal(err)
	}
	// The servers know the old key, which the list still tells.
	if machineNow(t, root) == was.ID || len(doc.Enroll) != 1 || len(doc.IfOldIsGone.Servers) != 2 {
		t.Errorf("the machine is %s, and doc = %+v", machineNow(t, root), doc)
	}
}

// TestAHealthyMachineIsRenewedOnlyWithYes pins that nothing changes without it, and the words
// for a person with it: what would shut out a computer that still runs as the old machine
// stands under that condition, and nothing else does.
func TestAHealthyMachineIsRenewedOnlyWithYes(t *testing.T) {
	root, was := renewable(t, func(root string, d *db.DB) {
		const client = "1111111111111111"
		if err := store.NewShared(root, client, d).Save(store.Binding{
			Name: "theirs", Owner: client, CWD: t.TempDir(), State: store.StateActive, Round: 2, CreatedAt: time.Now(), Serve: &store.ServeFacts{ClosedRound: 1},
		}); err != nil {
			t.Fatal(err)
		}
	})
	_, _, err := captureOutput(t, func() error { return run([]string{"machine", "renew"}) })
	if ce := requireCLIError(t, err, codeRefused, "relevo machine renew --yes"); !strings.Contains(ce.message, "nothing is wrong") || machineNow(t, root) != was.ID {
		t.Errorf("message %q, and the machine is %s", ce.message, machineNow(t, root))
	}
	out := output(t, "machine", "renew", "--yes")
	always, rest, _ := strings.Cut(out, "Only when no other computer still runs as the old machine")
	gone, after, _ := strings.Cut(rest, "If one does, run none of these")
	for part, wants := range map[string][]string{
		always: {machineNow(t, root), "of 1 bindings", ".stores.renewed-", ".worktrees", "1 rounds of clients", "on zen: relevo serve enroll "},
		gone:   {"relevo machine remove " + was.ID, "on zen: relevo serve revoke ", "on zen: relevo serve reassign "},
		after:  {"relevo machine rename <name>", "relevo machine invite"},
	} {
		for _, want := range wants {
			if !strings.Contains(part, want) || strings.Count(out, want) != 1 {
				t.Errorf("it does not say %q in its place, once:\n%s", want, out)
			}
		}
	}
}

// TestARenewalThatCouldNotSayIsTold is one whose process ended after it renewed: the same
// command says what it did, and makes no other machine.
func TestARenewalThatCouldNotSayIsTold(t *testing.T) {
	root, was := renewable(t, nil)
	done, err := convert.Renew(context.Background(), convert.Options{Root: root}, convert.Renewal{Ready: func(context.Context) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	out := output(t, "machine", "renew", "--yes")
	if !strings.Contains(out, done.Folder) || !strings.Contains(out, was.ID) || machineNow(t, root) != done.ID {
		t.Errorf("the machine is %s, want %s:\n%s", machineNow(t, root), done.ID, out)
	}
	_, _, err = captureOutput(t, func() error { return run([]string{"machine", "renew"}) })
	_ = requireCLIError(t, err, codeRefused, "relevo machine renew --yes")
}

// TestMachineRenewWaitsForWhatRunsHere has one thing at a time that goes on in the stores.
func TestMachineRenewWaitsForWhatRunsHere(t *testing.T) {
	pid, started, _ := sleeper(t)
	chain := func(machine, server string) func(string, *db.DB) {
		return func(_ string, d *db.DB) {
			if err := d.Tx(func(tx *db.Tx) error {
				return tx.ChainPut(db.ChainRow{ID: "ch-1", Name: "shop", Status: "running", Phase: "build", Step: "building", Plan: 1, Plans: 1, Server: server, CreatedAt: time.Now(), UpdatedAt: time.Now()})
			}); err != nil {
				t.Fatal(err)
			}
			if machine == "" {
				return
			}
			if _, err := dbtest.RawOpen(t, db.SharedPath(d.Dir())).Exec(`UPDATE chain SET machine = ?`, machine); err != nil {
				t.Fatal(err)
			}
		}
	}
	binding := func(owner string, change func(*store.Binding)) func(string, *db.DB) {
		return func(root string, d *db.DB) {
			b := store.Binding{Name: "web", Owner: owner, CWD: t.TempDir(), State: store.StateActive, Round: 3, CreatedAt: time.Now()}
			change(&b)
			if err := store.NewShared(root, owner, d).Save(b); err != nil {
				t.Fatal(err)
			}
		}
	}
	works := func(b *store.Binding) { b.Builder.PID, b.Builder.StartedAt = pid, started }
	unseen := func(root string, d *db.DB) {
		binding("", works)(root, d)
		if err := d.KVPut("serve.daemon", []byte(`[]`)); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		seed func(string, *db.DB)
		says string
	}{
		"what cannot be seen":        {unseen, "could not be seen"},
		"a round":                    {binding("", works), "web round 3"},
		"a served round":             {binding("1111111111111111", works), "web round 3"},
		"a round in the queue":       {binding("1111111111111111", func(b *store.Binding) { b.QueuedAt = time.Now() }), "web round 3"},
		"a chain":                    {chain("", ""), "chain shop"},
		"a chain on a server":        {chain("", "zen"), ""},
		"a chain of another machine": {chain("01OTHER", ""), ""},
		"a check": {func(_ string, d *db.DB) {
			key := db.RunnerKey{Binding: "ch-1", Round: 2, Part: "check"}
			if err := errors.Join(d.RunnerStart(db.Runner{Key: key, Token: "t", At: time.Now()}), d.RunnerRunning(key, pid, started)); err != nil {
				t.Fatal(err)
			}
		}, "check 2 of chain ch-1"},
	} {
		root, was := renewable(t, c.seed)
		_, _, err := captureOutput(t, func() error { return run([]string{"machine", "renew", "--yes"}) })
		if c.says == "" {
			if err != nil || machineNow(t, root) == was.ID {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		code := codeConflict
		if name == "what cannot be seen" {
			code = codeRefused
		}
		if ce := requireCLIError(t, err, code, ""); !strings.Contains(ce.message, c.says) || machineNow(t, root) != was.ID {
			t.Errorf("%s: message %q, and the machine is %s", name, ce.message, machineNow(t, root))
		}
	}
}

func TestMachineRenewRefusals(t *testing.T) {
	machineAt{t: t, home: t.TempDir()}.use()
	_ = requireCLIError(t, run([]string{"machine", "renew", "now"}), codeUsage, "")
	ce := requireCLIError(t, run([]string{"machine", "renew"}), codeRefused, "")
	if _, err := os.Stat(machineRoot()); !strings.Contains(ce.message, "no data yet") || !os.IsNotExist(err) {
		t.Errorf("message %q, and the root: %v", ce.message, err)
	}
}
