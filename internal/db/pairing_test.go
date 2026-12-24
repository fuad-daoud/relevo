package db_test

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
)

func writePrivate(t *testing.T, d *db.DB, fn func(*db.Tx) error) {
	t.Helper()
	write(t, d.Private(), fn)
}

// TestPeersAreSavedOverThemselves pins that a machine has one record, and that a handle
// without the private database has none of them.
func TestPeersAreSavedOverThemselves(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	far := db.Peer{Machine: "01FAR", PairedAt: listedAt}
	zen := db.Peer{Machine: "01ZEN", Address: "10.0.0.2:7433", Fingerprint: "sha256:ab", Dials: true, PairedAt: listedAt}
	writePrivate(t, d, func(tx *db.Tx) error {
		return errors.Join(tx.PeerPut(zen), tx.PeerPut(db.Peer{Machine: "01FAR", Address: "old", PairedAt: listedAt}), tx.PeerPut(far))
	})
	if got, err := d.Peers(); err != nil || !reflect.DeepEqual(got, []db.Peer{far, zen}) {
		t.Errorf("Peers = %+v, %v", got, err)
	}
	if _, err := d.SharedOnly().Peers(); !errors.Is(err, db.ErrSharedOnly) {
		t.Errorf("Peers of a shared handle = %v", err)
	}
	writePrivate(t, d, func(tx *db.Tx) error { return tx.PeerDelete("01ZEN") })
	if got, err := d.Peers(); err != nil || !reflect.DeepEqual(got, []db.Peer{far}) {
		t.Errorf("Peers after a delete = %+v, %v", got, err)
	}
}

// TestThereIsOneInvite pins that a new one takes the place of the last, and that the same
// one is saved over itself.
func TestThereIsOneInvite(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	if _, ok, err := d.InviteGet(); err != nil || ok {
		t.Fatalf("an invite before the first: %t, %v", ok, err)
	}
	first := db.Invite{ID: "a", Code: []byte{1}, ExpiresAt: listedAt}
	second := db.Invite{ID: "b", Code: []byte{2, 0}, ExpiresAt: listedAt.Add(time.Minute), Tries: 1}
	writePrivate(t, d, func(tx *db.Tx) error {
		return errors.Join(tx.InvitePut(first), tx.InvitePut(second), tx.InviteDelete("a"))
	})
	if got, ok, err := d.InviteGet(); err != nil || !ok || !reflect.DeepEqual(got, second) {
		t.Errorf("InviteGet = %+v, %t, %v, want the second", got, ok, err)
	}
	writePrivate(t, d, func(tx *db.Tx) error {
		if got, ok, err := tx.InviteGet(); err != nil || !ok || !reflect.DeepEqual(got, second) {
			t.Errorf("InviteGet in a transaction = %+v, %t, %v, want the second", got, ok, err)
		}
		return nil
	})
	second.Tries = 2
	writePrivate(t, d, func(tx *db.Tx) error { return tx.InvitePut(second) })
	if got, _, err := d.InviteGet(); err != nil || got.Tries != 2 {
		t.Errorf("InviteGet = %+v, %v, want the second try", got, err)
	}
	writePrivate(t, d, func(tx *db.Tx) error { return tx.InviteDelete("b") })
	if _, ok, err := d.InviteGet(); err != nil || ok {
		t.Errorf("a deleted invite is there: %t, %v", ok, err)
	}
}

// saidOf is what the list says of a machine, in order.
func saidOf(t *testing.T, d *db.DB, id string) (out []entry.Machine) {
	t.Helper()
	for _, e := range dbtest.Entries(t, d) {
		if e.Kind != entry.KindMachine || e.Key != id {
			continue
		}
		var v entry.Machine
		if err := json.Unmarshal(e.Value, &v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

// listOfAnother is a list of 01FAR with entries up to a number, as the exchange stores one.
func listOfAnother(t *testing.T, d *db.DB, id string, last int) {
	t.Helper()
	raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
	if _, err := raw.Exec(`INSERT INTO list (id, machine, public_key) VALUES (?, '01FAR', 'k')`, id); err != nil {
		t.Fatal(err)
	}
	for n := range last {
		if _, err := raw.Exec(`INSERT INTO entry (list, number, at, kind, key, value, files, hash, signature, applied)
			VALUES (?, ?, '2026-12-01T08:00:00.000Z', 'note', '', x'00', '[]', x'00', x'00', 1)`, id, n+1); err != nil {
			t.Fatal(err)
		}
	}
}

func endsOf(t *testing.T, d *db.DB) map[string]int64 {
	t.Helper()
	rows, err := dbtest.RawOpen(t, db.SharedPath(d.Dir())).Query(`SELECT id, COALESCE(ends_at, -1) FROM list WHERE machine = '01FAR'`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var at int64
		if err := rows.Scan(&id, &at); err != nil {
			t.Fatal(err)
		}
		out[id] = at
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestAMachineIsTakenInAndOut pins what is told of one: that it is in, once for however
// often it is saved, and that it is out with the last number held of its list, for good.
func TestAMachineIsTakenInAndOut(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	pair := func(name string) {
		write(t, d, func(tx *db.Tx) error { return tx.MachinePair(listedAt, "01FAR", name, "k") })
	}
	unpair := func() {
		write(t, d, func(tx *db.Tx) error { return tx.MachineUnpair(listedAt, "01FAR") })
	}
	present := func(name string) entry.Machine {
		return entry.Machine{Name: name, PublicKey: "k", State: entry.MachinePresent, Through: map[string]int64{}}
	}
	gone := entry.Machine{Name: "zen2", PublicKey: "k", State: entry.MachineRemoved, Through: map[string]int64{"one": 2}}

	pair("zen")
	pair("zen")
	pair("zen2")
	if m, ok, err := d.KnownMachine("01FAR"); err != nil || !ok || m != (db.KnownMachine{ID: "01FAR", Name: "zen2", PublicKey: "k"}) {
		t.Errorf("KnownMachine = %+v, %t, %v", m, ok, err)
	}
	listOfAnother(t, d, "one", 2)
	unpair()
	unpair()
	if got, want := saidOf(t, d, "01FAR"), []entry.Machine{present("zen"), present("zen2"), gone}; !reflect.DeepEqual(got, want) {
		t.Errorf("the list says %+v, want %+v", got, want)
	}
	if got := endsOf(t, d); !reflect.DeepEqual(got, gone.Through) {
		t.Errorf("its list ends at %v, want %v", got, gone.Through)
	}
	if all, err := d.KnownMachines(); err != nil || len(all) != 2 || all[0].ID != thisMachine || !all[1].Removed || all[1].Name != "zen2" {
		t.Errorf("KnownMachines = %+v, %v", all, err)
	}

	before := dbtest.SharedRows(t, d)
	refuses(t, d, "01FAR", "k", "it was removed")
	refuses(t, d, "01FAR", "another", "it was removed")
	refuses(t, d, "01NEW", "k", "its key is that of the machine 01FAR")
	if after := dbtest.SharedRows(t, d); !slices.Equal(before, after) || !reflect.DeepEqual(endsOf(t, d), gone.Through) || len(saidOf(t, d, "01FAR")) != 3 {
		t.Errorf("the refusals left\n%v\nof\n%v", after, before)
	}
}

// refuses wants a machine not to be paired, for the one reason, and the owner to be told what to do.
func refuses(t *testing.T, d *db.DB, id, key, why string) {
	t.Helper()
	err := d.Tx(func(tx *db.Tx) error { return tx.MachinePair(listedAt, id, "zen", key) })
	if !errors.Is(err, db.ErrInvalid) || !strings.Contains(err.Error(), why) || !strings.Contains(err.Error(), "has to become a new machine, with `relevo machine renew` there") {
		t.Errorf("MachinePair of %s with the key %s = %v, want %q", id, key, err, why)
	}
}

// TestAMachineHasOneKey pins that a machine that is in is known by the key it was introduced
// with, and that nobody else can have that.
func TestAMachineHasOneKey(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	write(t, d, func(tx *db.Tx) error { return tx.MachinePair(listedAt, "01FAR", "zen", "k") })
	refuses(t, d, "01FAR", "another", "it is known here by another key")
	refuses(t, d, "01NEW", "k", "its key is that of the machine 01FAR")
	refuses(t, d, "01NEW", storedKey(t, d), "its key is that of the machine "+thisMachine)
	if all, err := d.KnownMachines(); err != nil || len(all) != 2 {
		t.Errorf("KnownMachines = %+v, %v", all, err)
	}
}

// TestARemovalIsToldByEveryMachineThatSaysSo takes a machine out that another one took out already.
// This one may have more of its list, and says so once. Its name is told of again when another
// machine gave it one.
func TestARemovalIsToldByEveryMachineThatSaysSo(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
	arrives := func(stmt string) {
		t.Helper()
		if _, err := raw.Exec(stmt + ` WHERE id = '01FAR'`); err != nil {
			t.Fatal(err)
		}
	}
	said := func(want ...string) {
		t.Helper()
		var got []string
		for _, v := range saidOf(t, d, "01FAR") {
			got = append(got, v.Name+" "+v.State)
		}
		if !slices.Equal(got, want) {
			t.Errorf("the list says %v, want %v", got, want)
		}
	}
	pair := func(tx *db.Tx) error { return tx.MachinePair(listedAt, "01FAR", "zen", "k") }
	unpair := func(tx *db.Tx) error { return tx.MachineUnpair(listedAt, "01FAR") }

	write(t, d, pair)
	arrives(`UPDATE machine SET name = 'attic'`)
	write(t, d, pair)
	said("zen present", "zen present")
	arrives(`UPDATE machine SET removed_at = '2026-12-01T08:00:00.000Z'`)
	for range 2 {
		write(t, d, unpair)
		said("zen present", "zen present", "zen removed")
	}
}

// TestAnEarlierEndOfAListStays pins a machine another one took out already, at a number this
// one does not have yet.
func TestAnEarlierEndOfAListStays(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	write(t, d, func(tx *db.Tx) error { return tx.MachinePair(listedAt, "01FAR", "zen", "k") })
	listOfAnother(t, d, "one", 2)
	if _, err := dbtest.RawOpen(t, db.SharedPath(d.Dir())).Exec(`UPDATE list SET ends_at = 7 WHERE id = 'one'`); err != nil {
		t.Fatal(err)
	}
	write(t, d, func(tx *db.Tx) error { return tx.MachineUnpair(listedAt, "01FAR") })
	if got := endsOf(t, d)["one"]; got != 7 {
		t.Errorf("its list ends at %d, want 7", got)
	}
	if said := saidOf(t, d, "01FAR"); said[len(said)-1].Through["one"] != 2 {
		t.Errorf("the list says %+v, want what is held here", said)
	}
}

// TestAListIsPassedOnUpToItsEnd pins what a machine that joins late can get of one that was
// removed, from this one which has more of it.
func TestAListIsPassedOnUpToItsEnd(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	write(t, d, func(tx *db.Tx) error {
		err := tx.ListPut("one", "01FAR", "k")
		for n := range int64(3) {
			err = errors.Join(err, tx.EntryPut(entry.Entry{List: "one", Number: n + 1, At: listedAt, Kind: "note", Value: []byte("{}"), Signature: []byte("s")}, true))
		}
		return err
	})
	raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
	for end, want := range map[any]int64{nil: 3, 7: 3, 2: 2, 0: 0} {
		if _, err := raw.Exec(`UPDATE list SET ends_at = ? WHERE id = 'one'`, end); err != nil {
			t.Fatal(err)
		}
		heads, err := d.ListHeads()
		if err != nil {
			t.Fatal(err)
		}
		var last int64
		for _, h := range heads {
			if h.List == "one" {
				last = h.Number
			}
		}
		if got, err := d.ListRead("one", 0, 1<<30, 1<<20); err != nil || int64(len(got)) != want || last != want || len(heads) > 0 != (want > 0) {
			t.Errorf("ended at %v: %d entries of a list that ends with %d, %v, want %d", end, len(got), last, err, want)
		}
	}
}

func TestWhatIsNoOtherMachineIsNotPaired(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	for what, run := range map[string]func(*db.Tx) error{
		"no id":   func(tx *db.Tx) error { return tx.MachinePair(listedAt, "", "zen", "k") },
		"this":    func(tx *db.Tx) error { return tx.MachinePair(listedAt, thisMachine, "zen", "k") },
		"no name": func(tx *db.Tx) error { return tx.MachinePair(listedAt, "01FAR", "", "k") },
		"no key":  func(tx *db.Tx) error { return tx.MachinePair(listedAt, "01FAR", "zen", "") },
	} {
		if err := d.Tx(run); !errors.Is(err, db.ErrInvalid) {
			t.Errorf("%s: MachinePair = %v, want ErrInvalid", what, err)
		}
	}
	if err := d.Tx(func(tx *db.Tx) error { return tx.MachineUnpair(listedAt, "01FAR") }); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("MachineUnpair of an unknown one = %v", err)
	}
	putSetting(t, d, "a", `1`)
	if err := d.Tx(func(tx *db.Tx) error { return tx.MachineUnpair(listedAt, thisMachine) }); !errors.Is(err, db.ErrInvalid) {
		t.Errorf("MachineUnpair of this one = %v", err)
	}
	if _, ok, err := d.KnownMachine("01FAR"); err != nil || ok {
		t.Errorf("KnownMachine of an unknown one: %t, %v", ok, err)
	}
}
