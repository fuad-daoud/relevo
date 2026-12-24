package db_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/keys"
)

func newKey(t *testing.T) (key keys.Keypair, public string) {
	t.Helper()
	key, err := keys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return key, keys.MarshalPublic(key.Public, "")
}

func putSecret(t *testing.T, d *db.DB, name string, key keys.Keypair) {
	t.Helper()
	raw, err := keys.MarshalPrivate(key)
	if err == nil {
		err = db.SecretStore{DB: d}.SecretPut(name, raw, listedAt)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// listsUnder reads every list here and checks each from its first entry with one key, as
// another machine would that knows this one by it.
func listsUnder(t *testing.T, d *db.DB, publicKey string) map[string][]entry.Entry {
	t.Helper()
	heads, err := d.ListHeads()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]entry.Entry{}
	for _, h := range heads {
		if h.PublicKey != publicKey {
			t.Errorf("list %s has the key %s, want %s", h.List, h.PublicKey, publicKey)
		}
		all, err := d.ListRead(h.List, 0, 1<<30, 1<<30)
		if err != nil {
			t.Fatal(err)
		}
		var prev [32]byte
		for i, e := range all {
			if err := entry.Verify(publicKey, prev, e); err != nil || e.Number != int64(i)+1 {
				t.Fatalf("entry %d of %s: number %d, %v", i+1, h.List, e.Number, err)
			}
			prev = e.Hash
		}
		if h.Hash != prev {
			t.Errorf("the head of %s is not its last entry", h.List)
		}
		out[h.List] = all
	}
	return out
}

// unsigned is what the entries say, with the key of this machine left out.
func unsigned(t *testing.T, lists map[string][]entry.Entry) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for id, all := range lists {
		for _, e := range all {
			value := string(e.Value)
			if e.Kind == entry.KindMachine {
				var v entry.Machine
				if err := json.Unmarshal(e.Value, &v); err != nil {
					t.Fatal(err)
				}
				value = v.Name + " " + v.State
			}
			out[id] = append(out[id], fmt.Sprintf("%d %s %s %s %s %v", e.Number, entry.FormatTime(e.At), e.Kind, e.Key, value, e.Files))
		}
	}
	return out
}

// TestANewKeySignsTheWholeListAgain replaces the key of a store whose list is longer than what is
// read at once. Every entry says what it said, all of it can be checked with the new key, and a
// handle that has the old key in memory goes on in the same list.
func TestANewKeySignsTheWholeListAgain(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	fillStore(t, d)
	write(t, d, func(tx *db.Tx) error {
		for n := range 600 {
			if err := tx.SettingPut(db.Setting{Key: strconv.Itoa(n), Value: json.RawMessage(`"<é>"`), Machine: thisMachine}); err != nil {
				return err
			}
		}
		_, err := tx.EntryAppend(listedAt, "note", "n", 1, []string{"b", "a"})
		return errors.Join(err, tx.InstallationTouch(thisMachine, "renamed", listedAt))
	})
	other := openMachine(t, d.Dir())
	// The check that closes a store wants an object in every entry, and the note has a number.
	dbtest.RawOpen(t, db.SharedPath(d.Dir()))
	before := listsUnder(t, d, storedKey(t, d))

	key, public := newKey(t)
	if err := d.ClientKeyPut(listedAt, key, nil); err != nil {
		t.Fatal(err)
	}
	after := listsUnder(t, d, public)
	if want := unsigned(t, before); len(after) != 1 || !reflect.DeepEqual(unsigned(t, after), want) {
		t.Errorf("the entries say\n%v\nwant\n%v", unsigned(t, after), want)
	}
	if m, _, err := d.KnownMachine(thisMachine); err != nil || m.PublicKey != public || storedKey(t, d) != public {
		t.Errorf("this machine = %+v, %v", m, err)
	}
	for _, e := range dbtest.Entries(t, d) {
		var v entry.Machine
		if e.Kind == entry.KindMachine && (json.Unmarshal(e.Value, &v) != nil || v.PublicKey != public) {
			t.Errorf("entry %d names the key %q", e.Number, v.PublicKey)
		}
	}
	putSetting(t, other, "later", `1`)
	putSetting(t, d, "latest", `1`)
	if lists := listsUnder(t, d, public); len(lists) != 1 {
		t.Errorf("there are %d lists, want the one", len(lists))
	}
}

// TestTheKeyIsReplacedBeforeThereIsAList pins that the list then begins with the new key, and
// that what is stored with the key is there with it or not at all.
func TestTheKeyIsReplacedBeforeThereIsAList(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	old := storedKey(t, d)
	key, public := newKey(t)
	stop := errors.New("stop")
	if err := d.ClientKeyPut(listedAt, key, func(*db.Tx) error { return stop }); !errors.Is(err, stop) || storedKey(t, d) != old {
		t.Errorf("ClientKeyPut = %v, want the failure and the key as it was", err)
	}
	if err := d.ClientKeyPut(listedAt, key, func(tx *db.Tx) error { return tx.KVPut("beside", []byte("{}")) }); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := d.KVGet("beside"); err != nil || !ok {
		t.Errorf("what was stored with the key: %t, %v", ok, err)
	}
	putSetting(t, d, "a", `1`)
	listsUnder(t, d, public)
	requireTold(t, d, "machine "+thisMachine, "setting a")
}

func onServer(round db.Round, events ...db.Event) func(*db.Tx) error {
	return func(tx *db.Tx) error {
		return tx.BindingSave(db.BindingWrite{
			Binding: db.Binding{ID: "far", Name: "far", State: "active", Round: 1, Server: "contabo", Doc: "{}", CreatedAt: listedAt},
			Rounds:  []db.Round{round}, Events: events,
		})
	}
}

// TestAServerThatWorksForTheKey pins what a pairing looks at before it replaces the key.
func TestAServerThatWorksForTheKey(t *testing.T) {
	open := db.Round{Number: 1, StartedAt: listedAt, Outcome: "open"}
	over := db.Round{Number: 1, StartedAt: listedAt, ClosedAt: &listedAt, Outcome: "reported"}
	prompt := db.Event{Seq: 1, TS: listedAt, Round: 1, Direction: "to_builder", Kind: "prompt", Entry: `{"kind":"prompt"}`}
	chain := func(status string) func(*db.Tx) error {
		return func(tx *db.Tx) error {
			return tx.ChainPut(db.ChainRow{ID: "chain1", Name: "c", Server: "contabo", Status: status, Plan: 1, Plans: 1, Phase: "build", Step: "build", WorkflowJSON: []byte("{}"), CreatedAt: listedAt, UpdatedAt: listedAt})
		}
	}
	for name, c := range map[string]struct {
		do   func(*db.Tx) error
		want error
	}{
		"a round on a server":       {onServer(open, prompt), db.ErrOpenOnServer},
		"a chain on a server":       {chain("running"), db.ErrOpenOnServer},
		"a round that was not sent": {onServer(open), nil},
		"a round that is over":      {onServer(over, prompt), nil},
		"a chain that is over":      {chain("done"), nil},
		"a round on this machine":   {func(tx *db.Tx) error { return nil }, nil},
		"a client's round on this one": {func(tx *db.Tx) error {
			return tx.BindingSave(db.BindingWrite{
				Binding: db.Binding{ID: "served", Owner: "client", Name: "y", State: "active", Round: 1, Server: "s", Doc: "{}", CreatedAt: listedAt},
				Rounds:  []db.Round{open}, Events: []db.Event{prompt},
			})
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
			fillStore(t, d)
			write(t, d, c.do)
			if err := d.FreeOfServers(); !errors.Is(err, c.want) {
				t.Errorf("FreeOfServers = %v, want %v", err, c.want)
			}
		})
	}
}

// TestAPairedMachineKeepsItsKey pins when the key of a machine is its key for good. A refusal
// changes nothing, and the pairing counts after it ended too.
func TestAPairedMachineKeepsItsKey(t *testing.T) {
	for name, c := range map[string]struct {
		do     func(*testing.T, *db.DB)
		paired bool
	}{
		"a machine that was paired once": {func(t *testing.T, d *db.DB) {
			write(t, d, func(tx *db.Tx) error {
				return errors.Join(tx.MachinePair(listedAt, "01FAR", "zen", "k"), tx.MachineUnpair(listedAt, "01FAR"))
			})
		}, true},
		"a list of another machine": {func(t *testing.T, d *db.DB) { listOfAnother(t, d, "one", 1) }, true},
		"a peer that nothing was told of yet": {func(t *testing.T, d *db.DB) {
			writePrivate(t, d, func(tx *db.Tx) error { return tx.PeerPut(db.Peer{Machine: "01FAR", PairedAt: listedAt}) })
		}, true},
		"a machine that wrote a row": {func(t *testing.T, d *db.DB) {
			write(t, d, func(tx *db.Tx) error { return tx.InstallationTouch("01FAR", "zen", listedAt) })
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
			fillStore(t, d)
			c.do(t, d)
			before, was := listHeads(t, d), storedKey(t, d)
			key, public := newKey(t)
			err := d.ClientKeyPut(listedAt, key, func(*db.Tx) error {
				if c.paired {
					t.Error("what goes with the key was stored")
				}
				return nil
			})
			if !c.paired {
				if err != nil || storedKey(t, d) != public {
					t.Errorf("ClientKeyPut = %v, want the new key", err)
				}
				return
			}
			if !errors.Is(err, db.ErrPairedBefore) {
				t.Errorf("ClientKeyPut = %v, want ErrPairedBefore", err)
			}
			if storedKey(t, d) != was || !reflect.DeepEqual(listHeads(t, d), before) {
				t.Error("the refusal changed the key or a list")
			}
			// The key it has is no other one.
			raw, _, err := d.SecretGet(db.ClientKey)
			if err != nil {
				t.Fatal(err)
			}
			same, err := keys.ParsePrivate(raw)
			if err := errors.Join(err, d.ClientKeyPut(listedAt, same, nil)); err != nil {
				t.Errorf("the key it has: %v", err)
			}
		})
	}
}

func listHeads(t *testing.T, d *db.DB) []entry.Head {
	t.Helper()
	heads, err := d.ListHeads()
	if err != nil {
		t.Fatal(err)
	}
	return heads
}

// TestAKeyThatIsReplacedHalfWay stops it at each of its steps, in either database. The next
// process finds a key and a list that fit, or makes them fit with its first change, and the
// list has everything.
func TestAKeyThatIsReplacedHalfWay(t *testing.T) {
	saved := db.Step
	t.Cleanup(func() { db.Step = saved })
	between := false
	for at := 1; ; at++ {
		dir := filepath.Join(t.TempDir(), "stores")
		d := openMachine(t, dir)
		putSetting(t, d, "a", `1`)
		write(t, d, func(tx *db.Tx) error { return tx.InstallationTouch(thisMachine, "renamed", listedAt) })
		old := storedKey(t, d)
		key, public := newKey(t)
		taken := 0
		stopped := func() (stopped bool) {
			defer func() { stopped = recover() != nil }()
			db.Step = func(string) {
				if taken++; taken == at {
					panic("stopped")
				}
			}
			defer func() { db.Step = saved }()
			if err := d.ClientKeyPut(listedAt, key, nil); err != nil {
				t.Fatal(err)
			}
			return false
		}()
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
		next := openMachine(t, dir)
		under := storedKey(t, next)
		if under != old && under != public {
			t.Fatalf("at step %d the key is neither the old one nor the new one", at)
		}
		between = between || under == public && listHeads(t, next)[0].PublicKey == old
		if lost, err := next.KeyLost(); err != nil || lost {
			t.Errorf("at step %d the key is lost: %t, %v", at, lost, err)
		}
		putSetting(t, next, "b", `1`)
		listsUnder(t, next, under)
		requireTold(t, next, "machine "+thisMachine, "setting a", "machine "+thisMachine, "setting b")
		if !stopped {
			if under != public || !between {
				t.Errorf("after %d steps the key is the new one: %t, and it was stopped between the two databases: %t", at-1, under == public, between)
			}
			return
		}
	}
}

// TestAPairedMachineWithoutItsKeySignsNothing takes the key from a machine that was paired, in
// each way that needs no command. What it does from then on stays with it, its list ends, and
// the right key changes that only while nothing is missing from the list.
func TestAPairedMachineWithoutItsKeySignsNothing(t *testing.T) {
	setSecret := func(t *testing.T, dir, stmt string, args ...any) {
		t.Helper()
		if _, err := dbtest.RawOpen(t, db.PrivatePath(dir)).Exec(stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	for name, take := range map[string]func(t *testing.T, dir string){
		"its row is deleted": func(t *testing.T, dir string) { setSecret(t, dir, `DELETE FROM secret`) },
		"it is another key": func(t *testing.T, dir string) {
			key, _ := newKey(t)
			raw, err := keys.MarshalPrivate(key)
			if err != nil {
				t.Fatal(err)
			}
			setSecret(t, dir, `UPDATE secret SET value = ?`, raw)
		},
		"it cannot be read": func(t *testing.T, dir string) { setSecret(t, dir, `UPDATE secret SET value = x'00'`) },
	} {
		for _, changed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a change since %t", name, changed), func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "stores")
				d := openMachine(t, dir)
				write(t, d, func(tx *db.Tx) error { return tx.MachinePair(listedAt, "01FAR", "zen", "k") })
				putSetting(t, d, "a", `1`)
				raw, _, err := d.SecretGet(db.ClientKey)
				if err != nil {
					t.Fatal(err)
				}
				if old, err := d.OldCopy(); err != nil || old {
					t.Fatalf("OldCopy before = %t, %v", old, err)
				}
				before := listHeads(t, d)
				if err := d.Close(); err != nil {
					t.Fatal(err)
				}
				take(t, dir)

				d = openMachine(t, dir)
				lost := func(want bool) {
					t.Helper()
					for _, h := range []*db.DB{d, d.SharedOnly()} {
						if got, err := h.KeyLost(); err != nil || got != want {
							t.Errorf("KeyLost = %t, %v, want %t", got, err, want)
						}
					}
					if old, err := d.OldCopy(); err != nil || old != want {
						t.Errorf("OldCopy = %t, %v, want %t", old, err, want)
					}
				}
				lost(true)
				if err := d.Tx(func(tx *db.Tx) error { _, err := tx.EntryAppend(listedAt, "note", "n", 1, nil); return err }); !errors.Is(err, db.ErrKeyLost) {
					t.Errorf("EntryAppend = %v, want ErrKeyLost", err)
				}
				if changed {
					putSetting(t, d, "b", `1`)
					write(t, d, func(tx *db.Tx) error { return tx.MachineUnpair(listedAt, "01FAR") })
					if m, _, err := d.KnownMachine("01FAR"); err != nil || !m.Removed {
						t.Errorf("it cannot take a machine out: %+v, %v", m, err)
					}
				}
				if rows, err := d.Settings(false); err != nil || len(rows) != map[bool]int{false: 1, true: 2}[changed] {
					t.Errorf("the settings are %+v, %v", rows, err)
				}
				if got := listHeads(t, d); !reflect.DeepEqual(got, before) {
					t.Errorf("the list went from %+v to %+v", before, got)
				}
				setSecret(t, dir, `UPDATE secret SET value = ?`, raw)
				lost(changed)
				if d.Tx(func(tx *db.Tx) error { _, err := tx.EntryAppend(listedAt, "note", "n", struct{}{}, nil); return err }) == nil == changed {
					t.Errorf("with its key again it signs: %t", !changed)
				}
			})
		}
	}
}

// TestAStoreThatFailsIsNoLostKey pins that a key nobody could read just now is not told of as
// gone, which would send the owner to make a new machine.
func TestAStoreThatFailsIsNoLostKey(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	write(t, d, func(tx *db.Tx) error { return tx.MachinePair(listedAt, "01FAR", "zen", "k") })
	for _, what := range []string{"read secret", "read list", "read entry"} {
		mend := breakTable(t, d, what)
		if lost, err := d.KeyLost(); err == nil || lost {
			t.Errorf("it cannot %s: KeyLost = %t, %v", what, lost, err)
		}
		mend()
	}
	// This handle has a key that does not fit, and may find the right one stored.
	raw, _, err := d.SecretGet(db.ClientKey)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := newKey(t)
	putSecret(t, d, db.ClientKey, key)
	d = openMachine(t, d.Dir())
	if err := (db.SecretStore{DB: d}.SecretPut(db.ClientKey, raw, listedAt)); err != nil {
		t.Fatal(err)
	}
	mend := breakTable(t, d, "read secret")
	if err := d.Tx(func(tx *db.Tx) error { _, err := tx.EntryAppend(listedAt, "note", "n", 1, nil); return err }); err == nil || errors.Is(err, db.ErrKeyLost) {
		t.Errorf("EntryAppend = %v, want the failure", err)
	}
	mend()
	putSetting(t, d, "a", `1`)
	requireTold(t, d, "machine "+thisMachine, "machine 01FAR", "setting a")
}
