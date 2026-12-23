package relevo

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/mastermind"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// private is in everything this test keeps to one machine, and firstPrivatePID is a
// number no entry has for another reason.
const (
	private         = "PRIVATE-"
	firstPrivatePID = 918273000
)

// TestNothingPrivateIsSent runs a round and a chain and edits the settings on a machine where
// every secret, override, directory, process and session holds a marker, and looks for the
// markers in what the other machines would get.
//
// Free text may name a path, because it is history: a halt reason, a note, the command of
// a check. None of these is planted here.
func TestNothingPrivateIsSent(t *testing.T) {
	for name, c := range map[string]struct {
		remote string
		joins  bool
	}{
		"a login in the remote":     {"https://oauth2:" + private + "token@gitlab.com/o/r.git", false},
		"a directory as the remote": {"/home/me/" + private + "remotes/r.git", true},
	} {
		t.Run(name, func(t *testing.T) { requireNothingPrivateWith(t, c.remote, c.joins) })
	}
}

// requireNothingPrivateWith has the machine join another one, or be the one that is joined.
func requireNothingPrivateWith(t *testing.T, remote string, joins bool) {
	ctx := context.Background()
	// A chain starts in the directory its command runs in.
	repo := filepath.Join(t.TempDir(), private+"cwd", "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	rt, fg := chainRuntime(t)
	fg.repoFactsOrigin = remote
	rt.Store = storetest.At(t, filepath.Join(t.TempDir(), private+"state"))
	w := toldWorldOf(t, rt)
	w.fr.nextPID = firstPrivatePID
	plantMarkers(t, w, repo)

	if _, err := Bind(ctx, w.rt, BindOptions{Name: "webshop", Candidate: testClaudeRef, MasterMindID: "owner", CWD: repo, Gate: "make check"}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if _, err := Send(ctx, w.rt, "webshop", writePlan(t, "do it"), SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	b, err := w.rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	w.ticks(t, 3)
	w.closeRound(t, "webshop", "it is done")
	w.exit(t, b.Builder.PID, w.rt.Store.StreamPath("webshop", b.Round))
	w.ticks(t, 3)
	w.exit(t, w.fr.handles[len(w.fr.handles)-1].PID, w.rt.Store.GateLogPath("webshop", b.Round))
	w.ticks(t, 5)

	def := flowDefinition(t, flowCheckLogWorkflow)
	def.Name = "default"
	opts := startedChainOptions(t, ChainOptions{MasterMindID: "owner", Params: map[string]string{}})
	if _, err := chainStartDefinition(ctx, w.rt, opts, def); err != nil {
		t.Fatalf("chainStartDefinition: %v", err)
	}
	b = chainBinding(t, w.rt, "shop")
	w.closeRound(t, "shop", chainDoneBody())
	w.exit(t, b.Builder.PID, w.rt.Store.StreamPath("shop", b.Round))
	w.ticks(t, 5)
	check, ok, err := w.db.ChainCheckGet(flowChainRow(t, w.rt).ID, 1)
	if err != nil || !ok {
		t.Fatalf("the chain's check: %v, %v", ok, err)
	}
	w.exit(t, check.PID, check.Log)
	w.ticks(t, 5)
	b = chainBinding(t, w.rt, "shop-assistant")
	leaveOutput(t, w.rt, b, chainVerdictBody("pass"))
	w.exit(t, b.Builder.PID, w.rt.Store.StreamPath("shop-assistant", b.Round))
	w.ticks(t, 5)
	if c := flowChainRow(t, w.rt); c.Status != "done" {
		t.Fatalf("the chain is %s (%s), want done", c.Status, c.Reason)
	}
	if err := w.rt.Store.WithLock(func(tx *store.Tx) error {
		b, err := tx.Load("webshop")
		if err != nil {
			return err
		}
		b.Builder.RemoteStatus = private + "status"
		return tx.Save(b)
	}); err != nil {
		t.Fatalf("save the live details: %v", err)
	}
	for _, name := range []string{"webshop", "shop"} {
		if _, err := Done(ctx, w.rt, name); err != nil {
			t.Fatalf("Done %s: %v", name, err)
		}
	}
	requireNothingPrivate(t, w.db)
	requireNothingPrivateOnTheWire(t, w, joins)
}

// plantMarkers fills what belongs to this machine before any round runs.
func plantMarkers(t *testing.T, w *toldWorld, repo string) {
	t.Helper()
	if _, err := w.minds.Create(mastermind.Record{ID: "mm_ownerownerow", Name: "owner", HarnessKind: "claude", SessionID: private + "session", HostPID: firstPrivatePID, CWD: repo}); err != nil {
		t.Fatalf("create the mastermind: %v", err)
	}
	for _, c := range []db.Consent{db.ConsentYes, db.ConsentNo} {
		if err := w.db.SetSessionConsent("claude", private+"session-"+string(c), c, w.now); err != nil {
			t.Fatalf("SetSessionConsent: %v", err)
		}
	}
	s := config.Open(w.db)
	if err := s.PutSecret("server.contabo.token", []byte(private+"token")); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	if _, err := s.PutDoc(config.Doc{
		config.Accounts: json.RawMessage(`[{"name":"work","harness":"claude","config_dir":"/` + private + `login"},{"name":"home","harness":"codex","home":"/` + private + `home"}]`),
		config.Policy:   json.RawMessage(`{"max_switches":2,"serve":{"scope":{"slice":"` + private + `serve.slice"}}}`),
	}); err != nil {
		t.Fatalf("PutDoc: %v", err)
	}
	if err := s.PutLocal(config.Doc{config.Policy: json.RawMessage(`{"max_switches":2,"scan_patterns":["` + private + `override"]}`)}); err != nil {
		t.Fatalf("PutLocal: %v", err)
	}
	if _, err := s.PutDoc(config.Doc{config.Policy: json.RawMessage(`{"max_switches":3,"scan_patterns":["` + private + `override"]}`)}); err != nil {
		t.Fatalf("PutDoc over the override: %v", err)
	}
	if err := w.db.Private().Tx(func(tx *db.Tx) error {
		return errors.Join(
			tx.SecretPut("machine.tls.key", []byte(private+"certificate key"), w.now),
			tx.SecretPut("client.key.old", []byte(private+"old key"), w.now),
			tx.InvitePut(db.Invite{ID: "i", Code: []byte(private + "code"), ExpiresAt: w.now}),
			tx.PeerPut(db.Peer{Machine: "m_zen", Address: private + "address", Fingerprint: private + "fingerprint", PairedAt: w.now}))
	}); err != nil {
		t.Fatalf("plant a peer and an invite: %v", err)
	}
	// What the others are told of it.
	if err := w.db.Tx(func(tx *db.Tx) error { return tx.MachinePair(w.now, "m_zen", "zen", "ed25519 AAAA") }); err != nil {
		t.Fatalf("MachinePair: %v", err)
	}
}

// planted is where the markers must have been for the test to say anything.
var planted = map[string][]string{
	"private": {"secret.value", "session_consent.session_id", "kv.value_json", "live.doc", "invite.code", "peer.address"},
	"shared": {
		"setting_local.patch", "project_dir.common_dir", "session.session_id", "binding.cwd", "binding.local_doc", "event.path",
		"chain.repo", "chain.worktree", "chain.plan_paths", "chain_check.log", "chain_check.pid",
	},
}

// markersOf returns whether a text holds something that is of the machine of d alone.
func markersOf(d *db.DB) func(string) bool {
	markers := []string{private, strconv.Itoa(firstPrivatePID / 1000), d.Dir()}
	// The host of a remote is written in lower case, and a login beside it was once too.
	return func(s string) bool {
		return slices.ContainsFunc(markers, func(m string) bool { return strings.Contains(strings.ToLower(s), strings.ToLower(m)) })
	}
}

func requireNothingPrivate(t *testing.T, d *db.DB) {
	t.Helper()
	holds := markersOf(d)
	for file, path := range map[string]string{"private": db.PrivatePath(d.Dir()), "shared": db.SharedPath(d.Dir())} {
		raw := dbtest.RawOpen(t, path)
		for _, at := range planted[file] {
			table, column, _ := strings.Cut(at, ".")
			var all string
			if err := raw.QueryRow(`SELECT COALESCE(group_concat(CAST(` + column + ` AS TEXT)), '') FROM ` + table).Scan(&all); err != nil {
				t.Fatalf("%s: %v", at, err)
			}
			if !holds(all) {
				t.Errorf("no marker is in %s, so nothing was proved of it: %.200s", at, all)
			}
		}
	}
	list := dbtest.Entries(t, d)
	for _, e := range list {
		for _, text := range append([]string{e.Key, string(e.Value)}, e.Files...) {
			if holds(text) {
				t.Errorf("entry %d of %s %s holds a marker: %s", e.Number, e.Kind, e.Key, text)
			}
		}
	}
}
