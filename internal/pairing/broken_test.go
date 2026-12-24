package pairing

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/keys"
)

// breakIt makes one kind of access to a table fail, "read x" or "insert x" for one, and
// returns what mends it. "garble x" leaves every value of x there and unreadable.
func (h *home) breakIt(what string) (mend func()) {
	h.t.Helper()
	how, table, _ := strings.Cut(what, " ")
	var raw *sql.DB
	for _, path := range []string{db.SharedPath(h.db.Dir()), db.PrivatePath(h.db.Dir())} {
		in := dbtest.RawOpen(h.t, path)
		var n int
		if err := in.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table' AND name = ?`, table).Scan(&n); err != nil {
			h.t.Fatal(err)
		}
		if n == 1 {
			raw = in
		}
	}
	if raw == nil {
		h.t.Fatalf("there is no table %s", table)
	}
	broken, mended := []string{`CREATE TRIGGER broken BEFORE ` + how + ` ON ` + table + ` BEGIN SELECT RAISE(ABORT, 'broken'); END`}, []string{`DROP TRIGGER broken`}
	switch how {
	case "read":
		broken, mended = []string{`ALTER TABLE ` + table + ` RENAME TO broken`}, []string{`ALTER TABLE broken RENAME TO ` + table}
	case "garble":
		broken = []string{`CREATE TABLE kept AS SELECT name, value FROM ` + table, `UPDATE ` + table + ` SET value = X'00'`}
		mended = []string{`UPDATE ` + table + ` SET value = (SELECT value FROM kept WHERE kept.name = ` + table + `.name)`, `DROP TABLE kept`}
	}
	exec := func(stmts []string) {
		h.t.Helper()
		for _, stmt := range stmts {
			if _, err := raw.Exec(stmt); err != nil {
				h.t.Fatalf("%s: %v", stmt, err)
			}
		}
	}
	exec(broken)
	return func() { exec(mended) }
}

// TestAStoreThatFailsIsToldAndMended runs each command while one thing it reads or writes is
// broken. It has to say so, and to work once that is mended.
func TestAStoreThatFailsIsToldAndMended(t *testing.T) {
	type command struct {
		// ready brings zen to where the command has all of its work to do.
		ready  func(t *testing.T, zen *home)
		run    func(zen *home) error
		breaks []string
	}
	paired := func(t *testing.T, zen *home) { pair(t, zen, newHome(t, "laptop")); zen.halt() }
	var shared keys.Keypair
	sameKey := func(_ *testing.T, zen *home) { zen.giveServers("contabo"); shared = zen.self().Key }
	newKey := func(t *testing.T, zen *home) {
		sameKey(t, zen)
		if err := zen.Rekey(shared.Public); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]command{
		"list": {paired, func(zen *home) error { _, err := zen.Machines(); return err },
			[]string{"read secret", "read machine", "read peer"}},
		"key": {paired, func(zen *home) error { _, _, err := zen.Key("x"); return err },
			[]string{"read machine", "read peer"}},
		"stay": {paired, func(zen *home) error { _, err := zen.Waiting(); return err },
			[]string{"read invite", "read peer"}},
		"where to listen": {paired, func(zen *home) error { _, _, err := zen.wanted(); return err },
			[]string{"read invite", "read peer", "read kv"}},
		"stop listening": {nil, func(zen *home) error { return zen.quietNow() },
			[]string{"read invite", "read peer", "read machine"}},
		"drop an invite": {func(t *testing.T, zen *home) {
			zen.offer()
			zen.halt()
			zen.now = func() time.Time { return time.Now().Add(Life) }
		}, func(zen *home) error { _, _, err := zen.wanted(); return err }, []string{"delete invite"}},
		"invite": {nil, func(zen *home) error { _, err := zen.Offer(OfferOptions{Address: "127.0.0.1"}); return err },
			[]string{"read secret", "read list", "read kv", "read peer", "insert secret", "insert kv", "insert invite"}},
		"rename": {paired, func(zen *home) error { return zen.Rename("berlin") },
			[]string{"read peer", "update machine", "insert entry"}},
		"remove": {paired, func(zen *home) error { _, err := zen.Remove("laptop"); return err },
			[]string{"read peer", "read setting", "update machine", "insert entry", "delete peer"}},
		"new key": {sameKey, func(zen *home) error {
			err := zen.Rekey(shared.Public)
			if err == nil {
				zen.keeps(shared)
			}
			return err
		},
			[]string{"read secret", "read setting", "insert secret", "insert kv"}},
		"sign with a new key": {func(t *testing.T, zen *home) {
			sameKey(t, zen)
			mend := zen.breakIt("update entry")
			if err := zen.Rekey(shared.Public); err == nil || zen.self().Key.Public.Equal(shared.Public) {
				t.Fatalf("Rekey = %v, want it to stop once the key is stored", err)
			}
			mend()
		}, func(zen *home) error { return zen.ready() }, []string{"read list", "read entry", "update entry", "update list", "update machine"}},
		"count a try": {func(t *testing.T, zen *home) { zen.offer(); zen.halt() }, func(zen *home) error {
			invite, _, err := zen.db.InviteGet()
			id := invite.ID
			if err != nil {
				id = "unread"
			}
			return zen.ChangeInvite(id, func(v Invite) (Invite, bool) { return v, true })
		}, []string{"read invite", "insert invite"}},
		"let a machine in": {func(t *testing.T, zen *home) { zen.offer(); zen.halt() }, func(zen *home) error {
			invite, _, err := zen.db.InviteGet()
			if err != nil {
				return err
			}
			me, _ := zen.Self() // a zero key where the key cannot be read, which Admit has to read itself
			return zen.Admit(invite.ID, Peer{ID: "x", PairedAt: start}, me.Key.Public)
		}, []string{"read secret", "read list"}},
		"let a machine in once the list has one key": {func(t *testing.T, zen *home) { zen.offer(); zen.halt() }, func(zen *home) error {
			invite, _, err := zen.db.InviteGet()
			id := invite.ID
			if err != nil {
				id = "unread"
			}
			me, _ := zen.Self()
			return zen.letIn(id, Peer{ID: "x", PairedAt: start}, me.Key.Public)
		}, []string{"read invite", "read secret", "garble secret", "delete invite", "insert peer"}},
		"to enroll": {newKey, func(zen *home) error { _, _, err := zen.ToEnroll(); return err },
			[]string{"read kv", "read secret"}},
		"enrolled": {newKey, func(zen *home) error { return zen.Enrolled([]string{"contabo"}) },
			[]string{"read kv", "insert kv"}},
		"save a machine": {nil, func(zen *home) error {
			other := machine(t, "laptop")
			me, _ := zen.Self() // a zero key where the key cannot be read, which SavePeer has to read itself
			return zen.SavePeer(Peer{ID: other.ID, Name: other.Name, Key: other.Key.Public, PairedAt: time.Now()}, me.Key.Public)
		}, []string{"read secret", "garble secret", "insert peer", "insert machine", "insert entry"}},
	} {
		for _, what := range c.breaks {
			t.Run(name+"/"+what, func(t *testing.T) {
				zen := newHome(t, "zen")
				if c.ready != nil {
					c.ready(t, zen)
				}
				mend := zen.breakIt(what)
				// Start again would have the other machine run the same command against
				// what is still broken, and nobody would learn what is.
				if err := c.run(zen); err == nil || errors.Is(err, ErrStartAgain) {
					t.Errorf("nobody was told that it cannot %s: %v", what, err)
				}
				mend()
				if err := c.run(zen); err != nil {
					t.Errorf("once that works again: %v", err)
				}
				// A machine that shared nothing yet has no list.
				if heads, err := changes.Heads(zen.db); err != nil || len(heads) > 0 {
					zen.verifies()
				}
			})
		}
	}
}

// TestNobodyIsLetInBeforeTheListHasOneKey breaks what decides whether this machine's list
// has the key that the other one is told. The invite stays, for the next try.
func TestNobodyIsLetInBeforeTheListHasOneKey(t *testing.T) {
	zen := newHome(t, "zen")
	zen.offer()
	zen.halt()
	invite, _, err := zen.Invite()
	if err != nil {
		t.Fatal(err)
	}
	me := zen.self()
	mend := zen.breakIt("read list")
	if err := zen.Admit(invite.ID, Peer{ID: "x", PairedAt: start}, me.Key.Public); err == nil {
		t.Error("Admit let a machine in")
	}
	if _, err := zen.join(Invitation{Address: "127.0.0.1:1"}); err == nil || strings.Contains(err.Error(), "reach the other machine") {
		t.Errorf("Join = %v, want it to stop before it asks anyone", err)
	}
	mend()
	if _, ok, err := zen.Invite(); err != nil || !ok {
		t.Errorf("the invite is gone: %t, %v", ok, err)
	}
	if peers, err := zen.db.Peers(); err != nil || len(peers) != 0 {
		t.Errorf("peers = %v, %v, want none", peers, err)
	}
}

// TestWithoutItsKeyAPairedMachinePairsWithNoOther takes the key of a machine that was paired, and
// gives it another one by hand. It neither invites nor joins, says what to do, and signs nothing
// with the wrong key. It can still take a machine out, as its owner may have to.
func TestWithoutItsKeyAPairedMachinePairsWithNoOther(t *testing.T) {
	other, err := keys.MarshalPrivate(machine(t, "x").Key)
	if err != nil {
		t.Fatal(err)
	}
	for name, spoil := range map[string]func(s db.SecretStore) error{
		"a row that is gone": func(s db.SecretStore) error { return s.SecretDelete(db.ClientKey) },
		"another key":        func(s db.SecretStore) error { return s.SecretPut(db.ClientKey, other, start) },
	} {
		t.Run(name, func(t *testing.T) {
			zen, laptop, desk := newHome(t, "zen"), newHome(t, "laptop"), newHome(t, "desk")
			pair(t, zen, laptop)
			to := desk.offer()
			zen.offer()
			zen.halt()
			invite, _, err := zen.Invite()
			if err != nil {
				t.Fatal(err)
			}
			before, err := changes.Heads(zen.db)
			if err != nil {
				t.Fatal(err)
			}
			if err := spoil(db.SecretStore{DB: zen.db}); err != nil {
				t.Fatal(err)
			}
			zen.restart()
			_, offers := zen.Offer(OfferOptions{Address: "127.0.0.1"})
			_, joins := zen.join(to)
			letsIn := zen.Admit(invite.ID, Peer{ID: "x", PairedAt: start}, zen.self().Key.Public)
			for what, err := range map[string]error{"Offer": offers, "Join": joins, "Admit": letsIn} {
				if !errors.Is(err, db.ErrKeyLost) || !strings.Contains(err.Error(), "relevo machine renew") {
					t.Errorf("%s = %v, want ErrKeyLost and what to do", what, err)
				}
			}
			if lost, err := zen.db.KeyLost(); err != nil || !lost {
				t.Errorf("KeyLost = %t, %v", lost, err)
			}
			if after, err := changes.Heads(zen.db); err != nil || !slices.Equal(after, before) {
				t.Errorf("heads = %+v, %v, want them as they were: %+v", after, err, before)
			}
			if _, err := zen.Remove("laptop"); err != nil {
				t.Errorf("Remove = %v", err)
			}
			if _, ok, err := zen.Key(laptop.self().ID); err != nil || ok {
				t.Errorf("the laptop is trusted still: %t, %v", ok, err)
			}
			if after, err := changes.Heads(zen.db); err != nil || !slices.Equal(after, before) {
				t.Errorf("heads after the removal = %+v, %v, want them as they were: %+v", after, err, before)
			}
		})
	}
}

// TestDamagedRowsAreTold damages what this package alone writes.
func TestDamagedRowsAreTold(t *testing.T) {
	secret := func(name, value string) func(*home) error {
		return func(h *home) error { return db.SecretStore{DB: h.db}.SecretPut(name, []byte(value), start) }
	}
	kv := func(key string) func(*home) error {
		return func(h *home) error { return h.db.KVPut(key, []byte(`7`)) }
	}
	offer := func(h *home) error { _, err := h.Offer(OfferOptions{Address: "127.0.0.1"}); return err }
	for name, c := range map[string]struct {
		damage func(*home) error
		run    func(*home) error
		says   string
	}{
		"the place":                   {kv(listenKey), offer, "where this machine listens"},
		"the certificate":             {secret(tlsCertSecret, "no certificate"), offer, "certificate cannot be used"},
		"the certificate's key":       {secret(tlsKeySecret, "no private key"), offer, "certificate cannot be used"},
		"the certificate, to listen":  {secret(tlsKeySecret, "no private key"), func(h *home) error { return h.Listen(h.t.Context(), "127.0.0.1:0") }, "certificate cannot be used"},
		"the name, to listen":         {func(h *home) error { return os.Remove(filepath.Join(h.root, installation.FileName)) }, func(h *home) error { return h.Listen(h.t.Context(), "127.0.0.1:0") }, installation.FileName},
		"the name, to remove another": {func(h *home) error { return os.Remove(filepath.Join(h.root, installation.FileName)) }, func(h *home) error { _, err := h.Remove("x"); return err }, installation.FileName},
		"the name, to change it":      {func(h *home) error { return os.Remove(filepath.Join(h.root, installation.FileName)) }, func(h *home) error { return h.Rename("berlin") }, installation.FileName},
		"the name, for a new key":     {func(h *home) error { return os.Remove(filepath.Join(h.root, installation.FileName)) }, func(h *home) error { return h.Rekey(nil) }, installation.FileName},
		"the servers":                 {kv(enrollKey), func(h *home) error { _, _, err := h.ToEnroll(); return err }, "servers to enroll on"},
		"the servers, to strike one":  {kv(enrollKey), func(h *home) error { return h.Enrolled([]string{"contabo"}) }, "servers to enroll on"},
	} {
		t.Run(name, func(t *testing.T) {
			zen := newHome(t, "zen")
			if err := offer(zen); err != nil {
				t.Fatal(err)
			}
			if err := c.damage(zen); err != nil {
				t.Fatal(err)
			}
			if err := c.run(zen); err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("error = %v, want %q in it", err, c.says)
			}
		})
	}
	t.Run("the invite, to stop listening", func(t *testing.T) {
		zen := newHome(t, "zen")
		damaged := db.Invite{ID: "x", Code: []byte{1}, ExpiresAt: time.Now().Add(Life)}
		if err := zen.db.Private().Tx(func(t *db.Tx) error { return t.InvitePut(damaged) }); err != nil {
			t.Fatal(err)
		}
		if err := zen.quietNow(); err == nil || !strings.Contains(err.Error(), "no valid code") {
			t.Errorf("error = %v, want the invite named", err)
		}
		// What checks for secrets at the end reads the invite too.
		if err := zen.db.Private().Tx(func(t *db.Tx) error { return t.InviteDelete(damaged.ID) }); err != nil {
			t.Fatal(err)
		}
	})
}
