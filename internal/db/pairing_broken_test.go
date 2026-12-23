package db_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// TestAFailedStepOfAPairingIsTold breaks one access to one table at a time, and has each act
// on a machine, a peer or an invite return the failure and leave nothing of itself.
func TestAFailedStepOfAPairingIsTold(t *testing.T) {
	_, second := newKey(t)
	third, thirdKey := newKey(t)
	shared := func(fn func(*db.Tx) error) func(*db.DB) error {
		return func(d *db.DB) error { return d.Tx(fn) }
	}
	private := func(fn func(*db.Tx) error) func(*db.DB) error {
		return func(d *db.DB) error { return d.Private().Tx(fn) }
	}
	for name, c := range map[string]struct {
		run    func(*db.DB) error
		breaks string
	}{
		"pair": {shared(func(tx *db.Tx) error { return tx.MachinePair(listedAt, "01FAR", "far away", second) }),
			"read machine, insert machine, read entry, insert entry"},
		"unpair": {shared(func(tx *db.Tx) error { return tx.MachineUnpair(listedAt, "01FAR") }),
			"read machine, read list, update machine, update list, insert entry"},
		"machines": {func(d *db.DB) error { _, err := d.KnownMachines(); return err }, "read machine"},
		"machine":  {func(d *db.DB) error { _, _, err := d.KnownMachine("01FAR"); return err }, "read machine"},
		"peers":    {func(d *db.DB) error { _, err := d.Peers(); return err }, "read peer"},
		"save a peer": {private(func(tx *db.Tx) error { return tx.PeerPut(db.Peer{Machine: "01ZEN", PairedAt: listedAt}) }),
			"insert peer"},
		"delete a peer": {private(func(tx *db.Tx) error { return tx.PeerDelete("01FAR") }), "delete peer"},
		"invite":        {func(d *db.DB) error { _, _, err := d.InviteGet(); return err }, "read invite"},
		"save an invite": {private(func(tx *db.Tx) error { return tx.InvitePut(db.Invite{ID: "b", Code: []byte{1}, ExpiresAt: listedAt}) }),
			"delete invite, insert invite"},
		"delete an invite": {private(func(tx *db.Tx) error { return tx.InviteDelete("a") }), "delete invite"},
	} {
		for _, what := range strings.Split(c.breaks, ", ") {
			t.Run(name+"/"+what, func(t *testing.T) {
				d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
				putSetting(t, d, "a", `1`)
				write(t, d, func(tx *db.Tx) error { return tx.MachinePair(listedAt, "01FAR", "far", second) })
				listOfAnother(t, d, "01FAR", 2)
				writePrivate(t, d, func(tx *db.Tx) error {
					return errors.Join(tx.PeerPut(db.Peer{Machine: "01FAR", PairedAt: listedAt}),
						tx.InvitePut(db.Invite{ID: "a", Code: []byte{1}, ExpiresAt: listedAt}))
				})
				mend := breakTable(t, d, what)
				if err := c.run(d); err == nil {
					t.Errorf("it cannot %s and says nothing", what)
				}
				mend()
				if err := c.run(d); err != nil {
					t.Errorf("once that works again: %v", err)
				}
				dbtest.Entries(t, d)
			})
		}
	}
	for _, what := range []string{"read list", "read entry", "read peer", "insert secret", "update entry", "update list", "update machine"} {
		t.Run("replace the key/"+what, func(t *testing.T) {
			d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
			putSetting(t, d, "a", `1`)
			replace := func(d *db.DB) error { return d.ClientKeyPut(listedAt, third, nil) }
			mend := breakTable(t, d, what)
			if err := replace(d); err == nil {
				t.Errorf("it cannot %s and says nothing", what)
			}
			mend()
			dbtest.Entries(t, d)
			if err := replace(d); err != nil {
				t.Errorf("once that works again: %v", err)
			}
			listsUnder(t, d, thirdKey)
		})
	}
}

// breakTable makes one kind of access to a table fail, "read list" or "insert entry" for one,
// and returns what mends it.
func breakTable(t *testing.T, d *db.DB, what string) (mend func()) {
	t.Helper()
	how, table, _ := strings.Cut(what, " ")
	path := db.SharedPath(d.Dir())
	if table == "peer" || table == "invite" || table == "secret" {
		path = db.PrivatePath(d.Dir())
	}
	raw := dbtest.RawOpen(t, path)
	broken, mended := `CREATE TRIGGER broken BEFORE `+how+` ON `+table+` BEGIN SELECT RAISE(ABORT, 'broken'); END`, `DROP TRIGGER broken`
	if how == "read" {
		broken, mended = `ALTER TABLE `+table+` RENAME TO broken`, `ALTER TABLE broken RENAME TO `+table
	}
	exec := func(stmt string) {
		t.Helper()
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	exec(broken)
	return func() { exec(mended) }
}
