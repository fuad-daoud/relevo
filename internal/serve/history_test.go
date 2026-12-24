package serve

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/store"
)

func rawExec(t *testing.T, env *testEnv, statement string, args ...any) {
	t.Helper()
	if _, err := dbtest.RawOpen(t, db.SharedPath(env.srv.cfg.DB.Dir())).Exec(statement, args...); err != nil {
		t.Fatal(err)
	}
}

// makeOld makes the closed rounds of a binding what the conversion makes of them.
func makeOld(t *testing.T, env *testEnv, recordID string) {
	t.Helper()
	rawExec(t, env, `UPDATE served_round SET needs = ? WHERE binding_id = ?`, db.HistoryNeeds, recordID)
}

// historyOf collects as the client with that key does.
func historyOf(env *testEnv, kp keys.Keypair) client.History {
	servers := remote.Servers{"zen": {URL: env.ts.URL, Insecure: true}}
	return client.History{Client: client.New(servers, kp, time.Now)}
}

// TestAnyClientSeesOldHistoryAndNothingElse has a client ask for everything of another's
// round. While it is a new round, all of it is refused as if it was not there. As an old one
// it is listed with what a machine needs to make a binding for it, and given out whole, by
// these routes alone. A client that was revoked is refused all of it.
func TestAnyClientSeesOldHistoryAndNothingElse(t *testing.T) {
	ctx := t.Context()
	env := setupTestEnv(t, func(cfg *Config) { cfg.Audiences = []string{testAudience, remote.HostAudience("127.0.0.1")} })
	rt, _ := closedRound(t, env, "api")
	recordID := mustRecordID(t, rt.Store, "api")
	bob := addOwner(t, env, "bob")
	h := historyOf(env, bob.kp)
	whole := askManifest(t, env, "api", 1)
	hash := whole.Files[0].Hash
	ask := func() (rounds []remote.UnconfirmedRound, errs []error) {
		t.Helper()
		rounds, err := h.Unconfirmed(ctx, "zen")
		if err != nil {
			t.Fatal(err)
		}
		_, manifest := h.RoundManifest(ctx, "zen", recordID, 1)
		body, content := h.RoundContent(ctx, "zen", recordID, 1, hash, 0)
		if content == nil {
			_ = body.Close() // only whether it is given matters
		}
		return rounds, []error{manifest, content, h.ConfirmRound(ctx, "zen", recordID, 1, remote.ConfirmRequest{Manifest: strings.Repeat("0", 64)})}
	}
	hidden := func(what string) {
		t.Helper()
		rounds, errs := ask()
		if len(rounds) != 0 {
			t.Errorf("%s: the history lists %+v", what, rounds)
		}
		for i, err := range errs {
			if !remote.Is404(err) {
				t.Errorf("%s: request %d is answered with %v, want not found", what, i, err)
			}
		}
	}
	hidden("a new round")

	makeOld(t, env, recordID)
	rounds, errs := ask()
	if len(rounds) != 1 || rounds[0].Binding != recordID || rounds[0].Name != "api" || rounds[0].Round != 1 ||
		rounds[0].HandedOver == nil || rounds[0].HandedOver.RepoID != env.repoID {
		t.Errorf("the history lists %+v", rounds)
	}
	var refused *client.HTTPError
	if errs[0] != nil || errs[1] != nil || !errors.As(errs[2], &refused) || refused.Body.Code != remote.CodeManifestChanged {
		t.Errorf("the old round is answered with %v, want it given and another manifest refused", errs)
	}
	if mine := unconfirmed(t, env, env.kp); len(mine) != 0 {
		t.Errorf("the client that asked for the round is told of %+v without asking for history", mine)
	}
	if _, err := h.RoundManifest(ctx, "zen", recordID, 2); !remote.Is404(err) {
		t.Errorf("a round that is none is answered with %v", err)
	}
	if _, err := h.RoundContent(ctx, "zen", recordID, 1, strings.Repeat("0", 64), 0); !remote.Is404(err) {
		t.Errorf("a file of no round is answered with %v", err)
	}
	if resp, body := doSigned(t, env.ts, bob.kp, "GET", "/v1/bindings/"+recordID+"/rounds/1/manifest", nil, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("another client's binding answers %d %s", resp.StatusCode, body)
	}

	rawExec(t, env, `UPDATE binding SET link_machine = '', link_id = id WHERE id = ?`, recordID)
	hidden("a round that was given to one client")
	if mine := unconfirmed(t, env, env.kp); len(mine) != 1 {
		t.Errorf("the client that a round was given to is told of %+v", mine)
	}

	revoke(t, env, bob.id)
	if _, err := h.Unconfirmed(ctx, "zen"); !errors.As(err, &refused) || refused.Status != http.StatusForbidden && refused.Status != http.StatusUnauthorized {
		t.Errorf("a revoked client is answered with %v", err)
	}
}

// TestAnOldRoundIsHeldAsItIsNow pins what a word for a round needs: the hash of all that is
// there now. The same word once more, as after an answer that was lost, is taken too.
func TestAnOldRoundIsHeldAsItIsNow(t *testing.T) {
	ctx := t.Context()
	env := setupTestEnv(t, func(cfg *Config) { cfg.Audiences = []string{testAudience, remote.HostAudience("127.0.0.1")} })
	rt, _ := closedRound(t, env, "api")
	recordID := mustRecordID(t, rt.Store, "api")
	makeOld(t, env, recordID)
	rawExec(t, env, `UPDATE binding SET old_row = '{"writer":"x"}' WHERE id = ?`, recordID)
	rawExec(t, env, `UPDATE event SET old_entry = '{"note":"said otherwise"}' WHERE binding_id = ? AND seq = 1`, recordID)
	h := historyOf(env, addOwner(t, env, "bob").kp)

	m, err := h.RoundManifest(ctx, "zen", recordID, 1)
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		Binding    *string           `json:"binding"`
		OldRow     string            `json:"old_row"`
		OldEntries map[string]string `json:"old_entries"`
	}
	if err := json.Unmarshal(m.Old, &old); err != nil || old.Binding != nil || old.OldRow != `{"writer":"x"}` || old.OldEntries["1"] != `{"note":"said otherwise"}` {
		t.Errorf("what the conversion kept is told as %s, %v", m.Old, err)
	}
	if len(m.Commits) != 1 || m.DirtyCommit == "" {
		t.Errorf("the round has the commits %v and %q", m.Commits, m.DirtyCommit)
	}
	if resp, _ := doSigned(t, env.ts, env.kp, "POST", remote.HistoryRoundPath(recordID, 1, "held"), nil, ""); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a word that names no manifest is answered with %d", resp.StatusCode)
	}
	for range 2 {
		if err := h.ConfirmRound(ctx, "zen", recordID, 1, remote.ConfirmRequest{Manifest: m.Hash()}); err != nil {
			t.Fatal(err)
		}
	}
	if rounds, err := h.Unconfirmed(ctx, "zen"); err != nil || len(rounds) != 0 {
		t.Errorf("the history still lists %+v, %v", rounds, err)
	}
	served, err := rt.Store.ServedRounds(recordID)
	if err != nil || len(served) != 1 || served[0].ConfirmedAt == nil || served[0].Needs != db.HistoryNeeds {
		t.Errorf("the round is %+v, %v, want it confirmed and old", served, err)
	}
	if err := rt.Store.WithLock(func(tx *store.Tx) error { _, err := tx.Archive("api"); return err }); err != nil {
		t.Fatal(err)
	}
	gone, err := h.RoundManifest(ctx, "zen", recordID, 1)
	if err != nil || json.Unmarshal(gone.Old, &old) != nil || old.Binding == nil || !strings.Contains(*old.Binding, `"api"`) {
		t.Errorf("a binding that is off the live list is told as %s, %v", gone.Old, err)
	}
}

// TestAnOldRoundSaysNothingOfANewerOne has a binding go on after the conversion and leave the
// live list. Another client is given its old round as before, and nothing of the newer one.
func TestAnOldRoundSaysNothingOfANewerOne(t *testing.T) {
	ctx := t.Context()
	env := setupTestEnv(t, func(cfg *Config) { cfg.Audiences = []string{testAudience, remote.HostAudience("127.0.0.1")} })
	rt, _ := closedRound(t, env, "api")
	recordID := mustRecordID(t, rt.Store, "api")
	makeOld(t, env, recordID)
	const secret = "NEWROUND"
	// Every round of a server begins with this entry, in the save that begins it.
	prompt := store.LogEntry{TS: time.Now(), Round: 2, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true}
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		b, err := tx.Load("api")
		if err != nil {
			return err
		}
		b.Round, b.State, b.Halt, b.Gate = 2, store.StateNeedsYou, secret, secret
		b.LastVerdict = &store.Verdict{Round: 2, Verdict: "blocked", Reasons: []string{secret}}
		if err := tx.SaveWithLog(b, prompt); err != nil {
			return err
		}
		_, err = tx.Archive("api")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h := historyOf(env, addOwner(t, env, "bob").kp)
	m, err := h.RoundManifest(ctx, "zen", recordID, 1)
	if err != nil {
		t.Fatal(err)
	}
	all, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Files) == 0 || strings.Contains(string(all), secret) {
		t.Errorf("the old round is given as %s", all)
	}
	if rounds, err := h.Unconfirmed(ctx, "zen"); err != nil || len(rounds) != 1 {
		t.Errorf("the history lists %+v, %v, want the old round alone", rounds, err)
	}
}

// TestARoundWhoseRepositoryIsGone pins that an old round is given without commits when an older
// relevo deleted them, and that a new one is not: its repository may only be out of reach.
func TestARoundWhoseRepositoryIsGone(t *testing.T) {
	ctx := t.Context()
	env := setupTestEnv(t)
	rt, b := closedRound(t, env, "api")
	recordID := mustRecordID(t, rt.Store, "api")
	if err := os.Rename(b.Serve.BareRepo, b.Serve.BareRepo+".away"); err != nil {
		t.Fatal(err)
	}
	manifest := func() (m remote.Manifest, err error) {
		err = rt.Store.WithLock(func(tx *store.Tx) error { m, err = roundManifest(ctx, rt, tx, recordID, 1); return err })
		return m, err
	}
	for _, live := range []bool{true, false} {
		if !live {
			if err := rt.Store.WithLock(func(tx *store.Tx) error { _, err := tx.Archive("api"); return err }); err != nil {
				t.Fatal(err)
			}
		}
		rawExec(t, env, `UPDATE served_round SET needs = 1`)
		if m, err := manifest(); err == nil {
			t.Errorf("live %t: a new round is given with the commits %v", live, m.Commits)
		}
		makeOld(t, env, recordID)
		if m, err := manifest(); err != nil || len(m.Files) == 0 || len(m.Commits) != 0 {
			t.Errorf("live %t: the old round is %+v, %v", live, m, err)
		}
	}
}

// TestALongHistoryComesInPages asks for more rounds than one answer has. Every one comes
// once, the oldest first.
func TestALongHistoryComesInPages(t *testing.T) {
	ctx := t.Context()
	env := setupTestEnv(t, func(cfg *Config) { cfg.Audiences = []string{testAudience, remote.HostAudience("127.0.0.1")} })
	rt, _ := closedRound(t, env, "api")
	recordID := mustRecordID(t, rt.Store, "api")
	const many = 2*historyPage + 1
	rawExec(t, env, `DELETE FROM served_round`)
	rawExec(t, env, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?2)
		INSERT INTO served_round (binding_id, number, closed_at, manifest, needs)
		SELECT ?1, i, strftime('%Y-%m-%dT%H:%M:%S.000Z', 1700000000 - i, 'unixepoch'), '', 2 FROM n`, recordID, many)
	rounds, err := historyOf(env, env.kp).Unconfirmed(ctx, "zen")
	if err != nil || len(rounds) != many {
		t.Fatalf("the history has %d rounds, %v, want %d", len(rounds), err, many)
	}
	for i, r := range rounds {
		if r.Round != many-i {
			t.Fatalf("round %d comes at place %d, want the oldest first", r.Round, i)
		}
	}
	for _, after := range []string{"x", recordID + "/one"} {
		resp, body := doSigned(t, env.ts, env.kp, "GET", remote.HistoryPath+"?after="+after, nil, "")
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("after %q is answered with %d %s", after, resp.StatusCode, body)
		}
	}
	if resp, _ := doSigned(t, env.ts, env.kp, "GET", remote.HistoryPath+"/x/1/bundle", nil, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a part that is none is answered with %d", resp.StatusCode)
	}
}

// TestAMachineReadsItsOwnServersHistory collects in one process what the routes give to
// others: the same manifest, the files and the commits, and the server's next clean-up takes
// the confirmation for one of a client.
func TestAMachineReadsItsOwnServersHistory(t *testing.T) {
	ctx := t.Context()
	env := setupTestEnv(t)
	rt, _ := closedRound(t, env, "api")
	recordID := mustRecordID(t, rt.Store, "api")
	h := NewHistory(env.srv.cfg.DB, env.srv.cfg.Root, env.gitClient, time.Now)
	if _, err := h.RoundBundle(ctx, "", recordID, 1, ""); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the commits of a new round are given with %v", err)
	}
	if _, err := h.RoundContent(ctx, "", recordID, 1, "", 0); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a file of a new round is given with %v", err)
	}
	makeOld(t, env, recordID)
	rounds, err := h.Unconfirmed(ctx, "")
	if err != nil || len(rounds) != 1 {
		t.Fatalf("the history lists %+v, %v", rounds, err)
	}
	m, err := h.RoundManifest(ctx, "", recordID, 1)
	if err != nil || m.Hash() != askManifest(t, env, "api", 1).Hash() {
		t.Fatalf("the manifest is %+v, %v, want the one a client gets", m, err)
	}
	body, err := h.RoundContent(ctx, "", recordID, 1, m.Files[0].Hash, 1)
	if err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(body)
	_ = body.Close() // read to its end
	if err != nil || int64(len(rest)) != m.Files[0].Bytes-1 {
		t.Errorf("%d bytes of %s come from 1 on, %v", len(rest), m.Files[0].Name, err)
	}
	if _, err := h.RoundContent(ctx, "", recordID, 1, m.Files[0].Hash, m.Files[0].Bytes+1); err == nil {
		t.Error("a file is given from behind its end")
	}
	commits, err := h.RoundBundle(ctx, "", recordID, 1, "")
	if err != nil || commits == nil {
		t.Fatalf("the commits do not come: %v", err)
	}
	_ = commits.Close() // that there are some is enough
	if err := h.ConfirmRound(ctx, "", recordID, 1, remote.ConfirmRequest{Manifest: "x"}); !errors.Is(err, store.ErrRoundNotSettled) {
		t.Errorf("another manifest is taken with %v", err)
	}
	if err := h.ConfirmRound(ctx, "", recordID, 1, remote.ConfirmRequest{Manifest: m.Hash()}); err != nil {
		t.Error(err)
	}
	if left, err := h.Unconfirmed(ctx, ""); err != nil || len(left) != 0 {
		t.Errorf("%+v is still listed, %v", left, err)
	}
	broken := NewHistory(env.srv.cfg.DB, env.srv.cfg.Root, env.gitClient, time.Now)
	rawExec(t, env, `UPDATE binding SET owner = 'nobody' WHERE id = ?`, recordID)
	if _, err := broken.RoundManifest(ctx, "", recordID, 1); err == nil {
		t.Error("a client id that names no folder is taken")
	}
}
