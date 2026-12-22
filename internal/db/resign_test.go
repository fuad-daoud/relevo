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
		all, err := d.ListRead(h.List, 0, 1<<30)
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

// TestResignLeavesListsThatVerifyFromTheirFirstEntry signs a store again whose key was
// replaced once already, so that it has two lists, one of them longer than what is read at
// once. Every entry says what it said, and another handle goes on in the same list.
func TestResignLeavesListsThatVerifyFromTheirFirstEntry(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	fillStore(t, d)
	write(t, d, func(tx *db.Tx) error {
		for n := range 600 {
			if err := tx.SettingPut(db.Setting{Key: strconv.Itoa(n), Value: json.RawMessage(`"<é>"`), Machine: thisMachine}); err != nil {
				return err
			}
		}
		_, err := tx.EntryAppend(listedAt, "note", "n", 1, []string{"b", "a"})
		return err
	})
	second, _ := newKey(t)
	putSecret(t, d, db.ClientKey, second)
	other := openMachine(t, d.Dir())
	write(t, other, func(tx *db.Tx) error { return tx.InstallationTouch(thisMachine, "renamed", listedAt) })
	// The check that closes a store reads one list, and this one has two.
	dbtest.RawOpen(t, db.SharedPath(d.Dir()))
	before := map[string][]entry.Entry{}
	heads, err := d.ListHeads()
	if err != nil || len(heads) != 2 {
		t.Fatalf("heads = %v, %v, want two lists", heads, err)
	}
	for _, h := range heads {
		if before[h.List], err = d.ListRead(h.List, 0, 1<<30); err != nil {
			t.Fatal(err)
		}
	}

	third, public := newKey(t)
	putSecret(t, d, db.NextClientKey, third)
	write(t, d, func(tx *db.Tx) error { return tx.ListResign(listedAt, third) })

	after := listsUnder(t, d, public)
	if want := unsigned(t, before); !reflect.DeepEqual(unsigned(t, after), want) {
		t.Errorf("the entries say\n%v\nwant\n%v", unsigned(t, after), want)
	}
	if m, _, err := d.KnownMachine(thisMachine); err != nil || m.PublicKey != public {
		t.Errorf("this machine = %+v, %v", m, err)
	}
	for id, all := range after {
		for _, e := range all {
			var v entry.Machine
			if e.Kind == entry.KindMachine && (json.Unmarshal(e.Value, &v) != nil || v.PublicKey != public) {
				t.Errorf("entry %d of %s names the key %q", e.Number, id, v.PublicKey)
			}
		}
	}
	// Nobody has put the new key in its place yet.
	putSetting(t, other, "later", `1`)
	putSetting(t, d, "latest", `1`)
	if lists := listsUnder(t, d, public); len(lists) != 2 {
		t.Errorf("there are %d lists, want the two", len(lists))
	}
}

// TestResignInItsOwnTransactionGoesOn pins a caller that signs again and then adds entries,
// in a store that had no list before.
func TestResignInItsOwnTransactionGoesOn(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	key, public := newKey(t)
	putSecret(t, d, db.NextClientKey, key)
	write(t, d, func(tx *db.Tx) error {
		if err := tx.ListResign(listedAt, key); err != nil {
			return err
		}
		return tx.SettingPut(db.Setting{Key: "a", Value: json.RawMessage(`1`), Machine: thisMachine})
	})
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

// TestResignRefuses pins when what this machine wrote is signed for good. A refusal changes
// nothing, and the pairing counts after it ended too.
func TestResignRefuses(t *testing.T) {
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
		list string
		want error
	}{
		"a machine that was paired once": {
			do: func(tx *db.Tx) error {
				return errors.Join(tx.MachinePair(listedAt, "01FAR", "zen", "k"), tx.MachineUnpair(listedAt, "01FAR"))
			},
			want: db.ErrPairedBefore,
		},
		"a list of another machine":  {list: "one", want: db.ErrPairedBefore},
		"a round on a server":        {do: onServer(open, prompt), want: db.ErrOpenOnServer},
		"a chain on a server":        {do: chain("running"), want: db.ErrOpenOnServer},
		"a round that was not sent":  {do: onServer(open)},
		"a round that is over":       {do: onServer(over, prompt)},
		"a chain that is over":       {do: chain("done")},
		"a machine that wrote a row": {do: func(tx *db.Tx) error { return tx.InstallationTouch("01FAR", "zen", listedAt) }},
		"a round on this machine":    {do: func(tx *db.Tx) error { return nil }},
		"a client's round on this one": {do: func(tx *db.Tx) error {
			return tx.BindingSave(db.BindingWrite{
				Binding: db.Binding{ID: "served", Owner: "client", Name: "y", State: "active", Round: 1, Server: "s", Doc: "{}", CreatedAt: listedAt},
				Rounds:  []db.Round{open}, Events: []db.Event{prompt},
			})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
			fillStore(t, d)
			if c.do != nil {
				write(t, d, c.do)
			}
			if c.list != "" {
				listOfAnother(t, d, c.list, 1)
			}
			before, err := d.ListHeads()
			if err != nil {
				t.Fatal(err)
			}
			key, _ := newKey(t)
			if err := d.Tx(func(tx *db.Tx) error { return tx.ListResign(listedAt, key) }); !errors.Is(err, c.want) {
				t.Fatalf("ListResign = %v, want %v", err, c.want)
			}
			after, err := d.ListHeads()
			if err != nil {
				t.Fatal(err)
			}
			if same := reflect.DeepEqual(before, after); same != (c.want != nil) {
				t.Errorf("the lists are the same: %t", same)
			}
		})
	}
}

// TestResignIsWholeOrNotAtAll stops it at each of its steps. The list is then as it was, and
// can be gone on with, or is signed again as a whole.
func TestResignIsWholeOrNotAtAll(t *testing.T) {
	saved := db.Step
	t.Cleanup(func() { db.Step = saved })
	for at := 1; ; at++ {
		d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
		putSetting(t, d, "a", `1`)
		write(t, d, func(tx *db.Tx) error { return tx.InstallationTouch(thisMachine, "renamed", listedAt) })
		old := storedKey(t, d)
		key, public := newKey(t)
		putSecret(t, d, db.NextClientKey, key)
		taken, last := 0, ""
		stopped := func() (stopped bool) {
			defer func() { stopped = recover() != nil }()
			db.Step = func(name string) {
				last = name
				if taken++; taken == at {
					panic("stopped")
				}
			}
			defer func() { db.Step = saved }()
			write(t, d, func(tx *db.Tx) error { return tx.ListResign(listedAt, key) })
			return false
		}()
		under := old
		if !stopped || last == "committed" {
			under = public
		}
		putSetting(t, d, "b", `1`)
		listsUnder(t, d, under)
		requireTold(t, d, "machine "+thisMachine, "setting a", "machine "+thisMachine, "setting b")
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
		if !stopped {
			if at < 8 {
				t.Errorf("it took only %d steps", at-1)
			}
			return
		}
	}
}

// TestAUselessNextKeyIsNoKey pins a key that waits and that the list is not signed with, or
// that cannot be read: the stored one is this machine's.
func TestAUselessNextKeyIsNoKey(t *testing.T) {
	for name, raw := range map[string][]byte{"another": nil, "not a key": []byte("x")} {
		t.Run(name, func(t *testing.T) {
			d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
			// The check that closes a store reads one list, and this one gets two.
			dbtest.RawOpen(t, db.SharedPath(d.Dir()))
			putSetting(t, d, "a", `1`)
			second, public := newKey(t)
			putSecret(t, d, db.ClientKey, second)
			if raw == nil {
				waiting, _ := newKey(t)
				putSecret(t, d, db.NextClientKey, waiting)
			} else if err := (db.SecretStore{DB: d}.SecretPut(db.NextClientKey, raw, listedAt)); err != nil {
				t.Fatal(err)
			}
			putSetting(t, openMachine(t, d.Dir()), "b", `1`)
			heads, err := d.ListHeads()
			if err != nil || len(heads) != 2 || (heads[0].PublicKey != public && heads[1].PublicKey != public) {
				t.Errorf("heads = %+v, %v, want a list under the stored key", heads, err)
			}
			dbtest.Entries(t, d)
		})
	}
}
