package db_test

import (
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
)

// TestWhatAnExchangeLeftIsKeptWithThePeer saves it, and has it go when the machine is removed. When
// it joins again only how far it has each list stays. A machine that is no peer leaves nothing.
func TestWhatAnExchangeLeftIsKeptWithThePeer(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	far := db.Peer{Machine: "01FAR", PairedAt: listedAt}
	paired := func() { writePrivate(t, d, func(tx *db.Tx) error { return tx.PeerPut(far) }) }
	left := db.PeerSync{SyncedAt: listedAt.Add(time.Hour), Behind: 3, Skew: -1500 * time.Millisecond, Version: 2, Error: "refused"}
	is := func(when string, want []db.PeerSync, heads []db.PeerHead) {
		t.Helper()
		rows, err := d.Peers()
		if err != nil {
			t.Fatal(err)
		}
		var got []db.PeerSync
		for _, r := range rows {
			got = append(got, r.PeerSync)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", when, got, want)
		}
		if got, err := d.PeerHeads(); err != nil || !slices.Equal(got, heads) {
			t.Errorf("%s: the heads are %+v, %v, want %+v", when, got, err, heads)
		}
	}
	put := func(machine string, s db.PeerSync, heads []entry.Head) {
		t.Helper()
		if err := d.PeerSynced(machine, s, heads); err != nil {
			t.Fatal(err)
		}
	}
	put("01FAR", left, []entry.Head{{List: "a", Number: 1}})
	is("before it is a peer", nil, nil)
	paired()
	is("a new peer", []db.PeerSync{{}}, nil)
	put("01FAR", left, []entry.Head{{List: "a", Number: 1}, {List: "b", Number: 2}})
	put("01FAR", left, []entry.Head{{List: "a", Number: 5}, {List: "c", Number: 1}})
	put("01FAR", left, nil)
	heads := []db.PeerHead{{Machine: "01FAR", List: "a", Number: 5}, {Machine: "01FAR", List: "c", Number: 1}}
	is("after three exchanges", []db.PeerSync{left}, heads)
	paired()
	is("after it joined again", []db.PeerSync{{}}, heads)
	writePrivate(t, d, func(tx *db.Tx) error { return tx.PeerDelete("01FAR") })
	is("after it was removed", nil, nil)

	paired()
	for _, table := range []string{"peer", "peer_head"} {
		if _, err := dbtest.RawOpen(t, db.PrivatePath(d.Dir())).Exec(`ALTER TABLE ` + table + ` RENAME TO gone_` + table); err != nil {
			t.Fatal(err)
		}
		if err := d.PeerSynced("01FAR", left, []entry.Head{{List: "a", Number: 1}}); err == nil {
			t.Errorf("without %s it says nothing", table)
		}
	}
	if _, err := d.PeerHeads(); err == nil {
		t.Error("PeerHeads without its table says nothing")
	}
}

// TestAnEntryWakesWhoWaitsForOne pins what counts as news: a commit with an entry, not one
// without, and not one that failed.
func TestAnEntryWakesWhoWaitsForOne(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stores")
	d := openMachine(t, dir)
	shared := d.SharedOnly()
	first, second := shared.EntryAdded(), shared.EntryAdded()
	rung := func(c <-chan struct{}) bool {
		select {
		case <-c:
			return true
		default:
			return false
		}
	}
	write(t, d, func(tx *db.Tx) error { return tx.MetaPut("k", "v") })
	failed := errors.New("no")
	if err := d.Tx(func(tx *db.Tx) error {
		return errors.Join(tx.SettingPut(db.Setting{Key: "a", Value: []byte(`1`), Stamp: 5, Machine: thisMachine}), failed)
	}); !errors.Is(err, failed) {
		t.Fatal(err)
	}
	if rung(first) {
		t.Error("it woke for a commit without an entry")
	}
	putSetting(t, d, "a", `1`)
	if !rung(first) || !rung(second) {
		t.Error("an entry does not wake everyone")
	}
	if rung(shared.EntryAdded()) {
		t.Error("the next wait ends at once")
	}

	watched, err := shared.Commits(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer watched.Close()
	any := func(when string, want bool) {
		t.Helper()
		if got, err := watched.Any(t.Context()); err != nil || got != want {
			t.Errorf("%s: Any = %t, %v, want %t", when, got, err, want)
		}
	}
	any("before", false)
	putSetting(t, openMachine(t, dir), "b", `1`)
	any("after a commit of another handle", true)
	any("the next time", false)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := shared.Commits(t.Context()); err == nil {
		t.Error("a closed database can be watched")
	}
}

// TestAReadStopsAtItsNumber pins the bound that does not depend on the size of the entries.
func TestAReadStopsAtItsNumber(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	for _, key := range []string{"a", "b", "c", "d"} {
		putSetting(t, d, key, `1`)
	}
	own := dbtest.Entries(t, d)[0].List
	if got, err := d.ListRead(own, 1, 2, 1<<20); err != nil || len(got) != 2 || got[1].Number != 3 {
		t.Errorf("two entries after the first = %+v, %v", got, err)
	}
}

// TestEntriesNamingAFile finds each entry with the file, in every list, and none past the end of
// one that was cut.
func TestEntriesNamingAFile(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	_, key := newKey(t)
	write(t, d, func(tx *db.Tx) error { return tx.MachinePair(listedAt, "01FAR", "far", key) })
	listOfAnother(t, d, "01FAR", 4)
	raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
	for number, files := range map[int]string{1: `["aa"]`, 2: `["bb"]`, 3: `["bb","aa"]`, 4: `["aa"]`} {
		if _, err := raw.Exec(`UPDATE entry SET files = ? WHERE list = '01FAR' AND number = ?`, files, number); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := raw.Exec(`UPDATE list SET ends_at = 3 WHERE id = '01FAR'`); err != nil {
		t.Fatal(err)
	}
	if got, err := d.EntriesNaming("aa"); err != nil || !slices.Equal(got, []entry.Head{{List: "01FAR", Number: 1}, {List: "01FAR", Number: 3}}) {
		t.Errorf("EntriesNaming = %+v, %v, want the entries 1 and 3", got, err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.EntriesNaming("aa"); err == nil {
		t.Error("a closed database names entries")
	}
}
