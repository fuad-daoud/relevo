package doctor

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/view"
)

// TestExchangeChecksAreRowsOnlyWhenThereIsNews pins each row about the exchange with other
// machines, that there is none without news, and that what cannot be read is a failed probe.
func TestExchangeChecksAreRowsOnlyWhenThereIsNews(t *testing.T) {
	t.Parallel()
	do := func(d *db.DB, fn func(*db.Tx) error) {
		t.Helper()
		if err := d.Tx(fn); err != nil {
			t.Fatal(err)
		}
	}
	paired := func(d *db.DB) {
		t.Helper()
		other, err := keys.Generate()
		if err != nil {
			t.Fatal(err)
		}
		do(d, func(tx *db.Tx) error {
			return tx.MachinePair(time.Now(), "01TOWER", "tower", keys.MarshalPublic(other.Public, ""))
		})
	}
	note := func(change func(*db.SyncNotes)) func(d *db.DB) {
		return func(d *db.DB) {
			t.Helper()
			if err := d.NoteSync(change); err != nil {
				t.Fatal(err)
			}
		}
	}
	peer := func(s db.PeerSync) func(d *db.DB) {
		return func(d *db.DB) {
			t.Helper()
			paired(d)
			if err := d.Private().Tx(func(tx *db.Tx) error { return tx.PeerPut(db.Peer{Machine: "01TOWER", PairedAt: time.Now()}) }); err != nil {
				t.Fatal(err)
			}
			if err := d.PeerSynced("01TOWER", s, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	// untold has a binding of each of two machines whose list is here and does not have it.
	untold := func(d *db.DB) {
		t.Helper()
		raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
		for _, machine := range []string{"01TOWER", "01UNNAMED"} {
			for _, stmt := range []string{
				`INSERT INTO list (id, machine, public_key) VALUES ('L' || ?1, ?1, 'k')`,
				`INSERT INTO binding (id, machine, name, state, round, created_at, doc, updated_at) VALUES ('B' || ?1, ?1, 'old', 'done', 1, '', '{}', '')`,
			} {
				if _, err := raw.Exec(stmt, machine); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	type want struct {
		name, detail string
		failed       bool
	}
	for name, c := range map[string]struct {
		is   func(d *db.DB)
		want []want
	}{
		"nothing":      {func(*db.DB) {}, nil},
		"a paired one": {paired, nil},
		"an old copy":  {note(func(n *db.SyncNotes) { n.OldCopy = &entry.Head{Number: 1} }), []want{{"old copy", view.OldCopy, false}}},
		"a key is gone": {func(d *db.DB) {
			paired(d)
			if err := (db.SecretStore{DB: d}).SecretDelete(db.ClientKey); err != nil {
				t.Fatal(err)
			}
		}, []want{{"old copy", view.OldCopy, false}}},
		"stopped lists": {func(d *db.DB) {
			paired(d)
			heads, err := d.ListHeads()
			if err != nil || len(heads) != 1 {
				t.Fatalf("heads = %v, %v", heads, err)
			}
			note(func(n *db.SyncNotes) { n.Stopped = map[string][]string{"01TOWER": {heads[0].List, "01UNKNOWN"}} })(d)
		}, []want{{"stopped changes", "tower", false}}},
		"more of a removed one than the others get": {func(d *db.DB) {
			paired(d)
			raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
			for _, stmt := range []string{
				`INSERT INTO list (id, machine, public_key, ends_at) VALUES ('01LIST', '01TOWER', 'k', 0)`,
				`INSERT INTO entry (list, number, at, kind, key, value, files, hash, signature, applied)
					VALUES ('01LIST', 1, '2026-12-01T08:00:00.000Z', 'note', '', x'00', '[]', x'00', x'00', 1)`,
			} {
				if _, err := raw.Exec(stmt); err != nil {
					t.Fatal(err)
				}
			}
		}, []want{{"removed machine", "changes of tower that the other machines do not get; to pass them on, run `relevo machine remove 01TOWER` here", false}}},
		"clocks that are apart":           {peer(db.PeerSync{Version: 1, Skew: -61 * time.Second}), []want{{"machines", "the clock of tower is 1m behind the one here", false}}},
		"clocks that are nearly the same": {peer(db.PeerSync{Version: 1, Skew: time.Minute}), nil},
		"a clock that stops the exchange": {peer(db.PeerSync{Version: 1, Skew: time.Hour, Error: "clock"}), []want{{"machines", "nothing is exchanged: the clock of tower is 1h 0m ahead", false}}},
		"another version":                 {peer(db.PeerSync{Version: 2}), []want{{"machines", "upgrade this machine: it speaks sync 1, tower 2", false}}},
		"bindings of another way": {func(d *db.DB) { peer(db.PeerSync{Version: 1})(d); untold(d) },
			[]want{{"machines", "1 binding(s) of tower came here through an older relevo", false}, {"machines", "1 binding(s) of 01UNNAMED came", false}}},
		"rounds of a server that nobody collected": {func(d *db.DB) {
			peer(db.PeerSync{Version: 1})(d)
			raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
			for _, stmt := range []string{
				`INSERT INTO binding (id, machine, name, state, round, created_at, doc, updated_at, owner) VALUES
					('S', '01SERVER', 'old', 'done', 2, '', '{}', '', 'client'), ('O', '01LAPTOP', 'old', 'done', 2, '', '{}', '', '')`,
				`INSERT INTO round_file (binding_id, round, name, hash, bytes, mtime) VALUES
					('S', 1, 'a', 'h1', 1, ''), ('S', 1, 'b', 'h2', 1, ''), ('S', 2, 'c', 'h3', 1, ''), ('O', 2, 'c', 'h3', 1, '')`,
			} {
				if _, err := raw.Exec(stmt); err != nil {
					t.Fatal(err)
				}
			}
		}, []want{{"machines", "1 round(s) that 01SERVER ran have files here that were not collected", false}}},
		"bindings that may still be told of": {func(d *db.DB) { peer(db.PeerSync{Version: 1, Behind: 1})(d); untold(d) }, nil},
		"machines that cannot be read": {func(d *db.DB) {
			if _, err := dbtest.RawOpen(t, db.PrivatePath(d.Dir())).Exec(`DROP TABLE peer`); err != nil {
				t.Fatal(err)
			}
		}, []want{{"machines", "how the exchange with the other machines stands cannot be read", true}}},
		"notes that cannot be read": {func(d *db.DB) {
			if err := d.KVPut("sync.notes", []byte("[]")); err != nil {
				t.Fatal(err)
			}
		}, []want{{"old copy", "whether this data is an old copy cannot be read", true}, {"stopped changes", "which changes are not exchanged cannot be read", true}}},
		"a conflict that cannot be read": {func(d *db.DB) {
			raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
			if _, err := raw.Exec(`DROP TABLE setting_conflict`); err != nil {
				t.Fatal(err)
			}
		}, []want{{"setting conflicts", "a setting conflict cannot be read", true}}},
	} {
		d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "01LAPTOP", Label: "laptop"})
		if err != nil {
			t.Fatal(err)
		}
		c.is(d)
		got := exchangeChecks(d)
		if len(got) != len(c.want) {
			t.Errorf("%s: rows = %+v, want %+v", name, got, c.want)
		}
		for i := range min(len(got), len(c.want)) {
			if g, w := got[i], c.want[i]; g.Name != w.name || g.Severity != SevWarn || g.ProbeFailed != w.failed || !strings.Contains(g.Detail, w.detail) {
				t.Errorf("%s: row %d = %+v, want %+v", name, i, g, w)
			}
		}
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	}
}
