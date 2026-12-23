package db_test

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/keys"
)

const thisMachine = "01THIS"

var listedAt = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)

func openMachine(t *testing.T, dir string) *db.DB {
	t.Helper()
	d, err := db.Open(dir, db.Options{Machine: thisMachine, Label: "laptop"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func write(t *testing.T, d *db.DB, fn func(*db.Tx) error) {
	t.Helper()
	if err := d.Tx(fn); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func putSetting(t *testing.T, d *db.DB, key, value string) {
	t.Helper()
	write(t, d, func(tx *db.Tx) error {
		return tx.SettingPut(db.Setting{Key: key, Value: json.RawMessage(value), Stamp: 5, Machine: thisMachine})
	})
}

// told is this machine's list as lines of kind, key and, for a round, its phase.
func told(t *testing.T, d *db.DB) []string {
	t.Helper()
	var out []string
	for _, e := range dbtest.Entries(t, d) {
		line := string(e.Kind) + " " + e.Key
		if e.Kind == entry.KindRound {
			var r entry.Round
			if err := json.Unmarshal(e.Value, &r); err != nil {
				t.Fatalf("entry %d: %v", e.Number, err)
			}
			line += " " + string(r.Phase)
		}
		out = append(out, line)
	}
	return out
}

func requireTold(t *testing.T, d *db.DB, want ...string) {
	t.Helper()
	if got := told(t, d); !slices.Equal(got, want) {
		t.Fatalf("the list tells\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// forgetList takes the list out of a store, which is then one that was filled before
// there were lists.
func forgetList(t *testing.T, dir string) {
	t.Helper()
	raw := dbtest.RawOpen(t, db.SharedPath(dir))
	for _, stmt := range []string{
		`DELETE FROM entry`, `DELETE FROM list`, `DELETE FROM store_meta WHERE key = 'own_list'`,
		`UPDATE machine SET public_key = ''`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

// fillStore writes one of everything, in another order than the list has, and what is no
// news of this machine: a client's binding with its repository, and another machine's
// rows.
func fillStore(t *testing.T, d *db.DB) {
	t.Helper()
	halted := "halted"
	at := func(h int) time.Time { return listedAt.Add(time.Duration(h) * time.Hour) }
	prompt := func(n int, when time.Time) db.Event {
		return db.Event{Seq: n, TS: when, Round: n, Direction: "to_builder", Kind: "prompt", Entry: `{"kind":"prompt"}`}
	}
	write(t, d, func(tx *db.Tx) error {
		project, err := tx.ProjectSeen("https://example.com/a/one", "/one", at(0))
		if err != nil {
			return err
		}
		served, err := tx.ProjectSeen("https://example.com/b/served", "/served", at(0))
		if err != nil {
			return err
		}
		return errors.Join(
			tx.ChainPut(db.ChainRow{ID: "chain1", Name: "c", Status: "running", Plan: 1, Plans: 1, Phase: "build", Step: "build", WorkflowJSON: []byte("{}"), CreatedAt: at(4), UpdatedAt: at(4)}),
			tx.BindingSave(db.BindingWrite{
				Binding: db.Binding{ID: "young", Name: "young", State: "active", Round: 1, Doc: "{}", CreatedAt: at(5)},
				Rounds:  []db.Round{{Number: 1, StartedAt: at(6), Outcome: "open"}}, // a runner was chosen and nothing sent
			}),
			tx.BindingSave(db.BindingWrite{
				Binding: db.Binding{ID: "old", Name: "old", State: "active", Round: 2, Project: project.ID, Doc: "{}", CreatedAt: at(1)},
				Rounds:  []db.Round{{Number: 1, StartedAt: at(2), Outcome: "open"}, {Number: 2, StartedAt: at(7), Outcome: "open", NeedsOwner: &halted}},
				Events:  []db.Event{prompt(1, at(2)), prompt(2, at(7))},
			}),
			tx.BindingSave(db.BindingWrite{
				Binding: db.Binding{ID: "theirs", Owner: "client", Name: "x", State: "active", Round: 1, Project: served.ID, Doc: "{}", CreatedAt: at(1)},
				Rounds:  []db.Round{{Number: 1, StartedAt: at(2), Outcome: "open"}},
				Events:  []db.Event{prompt(1, at(2))},
			}),
			tx.SettingPut(db.Setting{Key: "b", Value: json.RawMessage(`1`), Machine: thisMachine}),
			tx.SettingPut(db.Setting{Key: "a", Value: json.RawMessage(`1`), Machine: thisMachine}),
			tx.SettingPut(db.Setting{Key: "far", Value: json.RawMessage(`1`), Machine: "01OTHER", Stamp: 9}),
			limitPut(tx, db.Limit{Subject: "acme@work", Value: json.RawMessage(`[]`), Stamp: 1}),
			limitPut(tx, db.Limit{Scope: db.ServeScope, Subject: "acme", Value: json.RawMessage(`[]`), Stamp: 1}),
			limitPut(tx, db.Limit{Subject: "far", Value: json.RawMessage(`[]`), Stamp: 1, Machine: "01OTHER"}),
		)
	})
}

func limitPut(tx *db.Tx, l db.Limit) error {
	_, err := tx.LimitPut(l)
	return err
}

func projectID(t *testing.T, d *db.DB, url string) (id string) {
	t.Helper()
	raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
	if err := raw.QueryRow(`SELECT id FROM project WHERE origin_url = ?`, url).Scan(&id); err != nil {
		t.Fatalf("project of %s: %v", url, err)
	}
	return id
}

// wantFilled is the list of fillStore's store.
func wantFilled(t *testing.T, d *db.DB) []string {
	return []string{
		"machine " + thisMachine,
		"project " + projectID(t, d, "https://example.com/a/one"),
		"setting a", "setting b",
		"limit /acme@work",
		"binding old", "round old/1 finished",
		"chain chain1",
		"binding young",
		"round old/2 needs_owner",
	}
}

// TestOpeningTheListTellsWhatIsThere opens the list of a store that was filled without
// one. Every row of this machine is told once and in the order another machine can take
// them in, and opening it again adds nothing.
func TestOpeningTheListTellsWhatIsThere(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stores")
	d := openMachine(t, dir)
	fillStore(t, d)
	forgetList(t, dir)
	for i, want := range []bool{true, false} {
		if opened, err := d.ListOpen(listedAt); err != nil || opened != want {
			t.Fatalf("ListOpen, call %d = %t, %v, want %t", i+1, opened, err, want)
		}
		requireTold(t, d, wantFilled(t, d)...)
	}
}

// TestAnOpeningPaysWhatARoundOwes: what came late to a round before there was a list is in
// the opening, so the round's last file is no news of it.
func TestAnOpeningPaysWhatARoundOwes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stores")
	d := openMachine(t, dir)
	fillStore(t, d)
	forgetList(t, dir)
	late := func(tx *db.Tx) error {
		return tx.BindingSave(db.BindingWrite{
			Binding: db.Binding{ID: "old"}, Unsettled: []int{1},
			Events: []db.Event{{Seq: 9, TS: listedAt, Round: 1, Direction: "to_planner", Kind: "note", Entry: `{"kind":"note"}`}},
		})
	}
	write(t, d, late)
	if owing, err := d.RoundsOwing("old"); err != nil || !slices.Equal(owing, []int{1}) || len(told(t, d)) > 0 {
		t.Fatalf("owing = %v, %v and the list tells %v, want a round that owes and no list", owing, err, told(t, d))
	}
	if _, err := d.ListOpen(listedAt); err != nil {
		t.Fatal(err)
	}
	if owing, err := d.RoundsOwing("old"); err != nil || len(owing) > 0 {
		t.Errorf("owing = %v, %v, want nothing after the list was opened", owing, err)
	}
	if got := lastValue[entry.Round](t, d, entry.KindRound, "old/1"); len(got.Events) != 2 {
		t.Errorf("the opening tells of %d events, want the late one too", len(got.Events))
	}
}

// TestAChangeThatOpensTheListIsToldOnce pins the first change in a store without a list:
// the list begins with what is there, the change included, and does not tell of it again.
func TestAChangeThatOpensTheListIsToldOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stores")
	d := openMachine(t, dir)
	fillStore(t, d)
	forgetList(t, dir)
	putSetting(t, d, "b", `2`)
	requireTold(t, d, wantFilled(t, d)...)
	putSetting(t, d, "b", `3`)
	requireTold(t, d, append(wantFilled(t, d), "setting b")...)
}

// TestAppendInATransactionThatOpensTheList pins a caller that adds an entry of its own
// between changes: those before it are in the opening, those after it follow.
func TestAppendInATransactionThatOpensTheList(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	write(t, d, func(tx *db.Tx) error {
		if err := tx.SettingPut(db.Setting{Key: "a", Value: json.RawMessage(`1`), Machine: thisMachine}); err != nil {
			return err
		}
		if _, err := tx.EntryAppend(listedAt, "note", "n\xff", map[string]int{"x": 1}, []string{"b", "a", "b"}); err != nil {
			return err
		}
		return tx.SettingPut(db.Setting{Key: "b", Value: json.RawMessage(`1`), Machine: thisMachine})
	})
	requireTold(t, d, "machine "+thisMachine, "setting a", "note n�", "setting b")
	if e := dbtest.Entries(t, d)[2]; !slices.Equal(e.Files, []string{"a", "b"}) || string(e.Value) != `{"x":1}` || !e.At.Equal(listedAt) {
		t.Errorf("entry = %+v", e)
	}
}

// TestTwoProcessesOpenTheListOnce lets processes make the first change in a store that was
// filled without a list, at one instant.
func TestTwoProcessesOpenTheListOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stores")
	d, err := db.Open(dir, db.Options{Machine: appenders})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	const filled = 40
	for n := range filled {
		write(t, d, func(tx *db.Tx) error {
			return tx.SettingPut(db.Setting{Key: "old/" + strconv.Itoa(n), Value: json.RawMessage(`1`), Machine: appenders})
		})
	}
	forgetList(t, dir)
	children := []*child{startChild(t, childSettings, dir), startChild(t, childSettings, dir)}
	for _, c := range children {
		_ = c.start.Close()
	}
	for i, c := range children {
		if err := c.wait(); err != nil {
			t.Fatalf("process %d: %v: %s", i, err, c.errOut)
		}
	}
	lines := told(t, d)
	if want := 1 + filled + 2*childTxs; len(lines) != want {
		t.Errorf("the list has %d entries, want %d", len(lines), want)
	}
	slices.Sort(lines)
	if n := len(slices.Compact(lines)); n != 1+filled+2*childTxs {
		t.Errorf("only %d things are told of: one is told twice", n)
	}
}

// TestAnEntryCommitsWithItsChange pins both halves: a transaction that fails leaves
// neither, and a change whose entry cannot be written is not made.
func TestAnEntryCommitsWithItsChange(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stores")
	d := openMachine(t, dir)
	putSetting(t, d, "a", `1`)
	stop := errors.New("stop")
	err := d.Tx(func(tx *db.Tx) error {
		if err := tx.SettingPut(db.Setting{Key: "b", Value: json.RawMessage(`1`), Machine: thisMachine}); err != nil {
			return err
		}
		if _, err := tx.EntryAppend(listedAt, "note", "n", 1, nil); err != nil {
			return err
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("Tx = %v", err)
	}
	requireTold(t, d, "machine "+thisMachine, "setting a")

	raw := dbtest.RawOpen(t, db.SharedPath(dir))
	if _, err := raw.Exec(`CREATE TRIGGER no_more BEFORE INSERT ON entry BEGIN SELECT RAISE(ABORT, 'no more entries'); END`); err != nil {
		t.Fatal(err)
	}
	err = d.Tx(func(tx *db.Tx) error {
		return tx.SettingPut(db.Setting{Key: "a", Value: json.RawMessage(`2`), Stamp: 9, Machine: thisMachine})
	})
	if err == nil || !strings.Contains(err.Error(), "no more entries") {
		t.Fatalf("a change whose entry fails = %v, want the failure", err)
	}
	rows, err := d.Settings(false)
	if err != nil || len(rows) != 1 || string(rows[0].Value) != `1` {
		t.Errorf("the setting = %+v, %v, want it as it was", rows, err)
	}
}

// TestListReadIsBounded reads a list in parts: each has what fits, and an entry that is
// larger than the bound comes alone rather than never.
func TestListReadIsBounded(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	for _, key := range []string{"a", "b", "c"} {
		putSetting(t, d, key, `"`+strings.Repeat("x", 5000)+`"`)
	}
	heads, err := d.ListHeads()
	if err != nil || len(heads) != 1 || heads[0].Number != 4 || heads[0].Machine != thisMachine {
		t.Fatalf("heads = %+v, %v", heads, err)
	}
	for _, c := range []struct {
		after    int64
		maxBytes int
		want     int
	}{{0, 0, 1}, {1, 100, 1}, {1, 11_000, 2}, {1, 1 << 20, 3}, {4, 1 << 20, 0}} {
		got, err := d.ListRead(heads[0].List, c.after, c.maxBytes)
		if err != nil || len(got) != c.want {
			t.Errorf("after %d with %d bytes: %d entries, %v, want %d", c.after, c.maxBytes, len(got), err, c.want)
		}
	}
	if got, err := d.ListRead("no list", 0, 100); err != nil || got != nil {
		t.Errorf("a list that is not there = %v, %v", got, err)
	}
}

// TestAHandleWithoutAMachineHasNoList pins the handles that only look: the rows they may
// write make no entry and they refuse to add one.
func TestAHandleWithoutAMachineHasNoList(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	putSetting(t, d, "a", `1`)
	if heads, err := d.ListHeads(); err != nil || len(heads) != 0 {
		t.Errorf("heads = %v, %v, want none", heads, err)
	}
	if _, err := d.ListOpen(listedAt); !errors.Is(err, db.ErrNoList) {
		t.Errorf("ListOpen = %v, want ErrNoList", err)
	}
	if _, ok, err := d.SecretGet(db.ClientKey); err != nil || ok {
		t.Errorf("it has a key: %t, %v", ok, err)
	}
}

// TestAReadOnlyHandleHasNoKey pins that a handle opened for reading reads the lists and
// holds nothing that could sign.
func TestAReadOnlyHandleHasNoKey(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stores")
	putSetting(t, openMachine(t, dir), "a", `1`)
	d, err := db.Open(dir, db.Options{Machine: thisMachine, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	requireTold(t, d, "machine "+thisMachine, "setting a")
	if d.CanSign() {
		t.Error("it holds the key")
	}
}

// TestTheHandleForChangesCannotReadSecrets pins what SharedOnly takes away, and that the
// rest works without it.
func TestTheHandleForChangesCannotReadSecrets(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	only := d.SharedOnly()
	if only.Private() != nil {
		t.Fatal("Private is not nil")
	}
	if only.SharedOnly().Private() != nil {
		t.Error("Private of a second one is not nil")
	}
	for _, query := range []string{`SELECT * FROM secret`, `ATTACH '` + db.PrivatePath(d.Dir()) + `' AS p`} {
		if err := only.QueryReadOnly(t.Context(), query, func([]string, []any) error { return nil }); err == nil {
			t.Errorf("%s was answered", query)
		}
	}
	_, _, read := only.SecretGet(db.ClientKey)
	_, names := only.SecretNames()
	stored := db.SecretStore{DB: only}.SecretPut(db.ClientKey, []byte("x"), listedAt)
	_, _, kv := only.KVGet("k")
	for what, err := range map[string]error{"SecretGet": read, "SecretNames": names, "SecretPut": stored, "KVGet": kv} {
		if !errors.Is(err, db.ErrSharedOnly) {
			t.Errorf("%s = %v, want ErrSharedOnly", what, err)
		}
	}
	write(t, only, func(tx *db.Tx) error {
		_, err := tx.EntryAppend(listedAt, "note", "n", struct{}{}, nil)
		return err
	})
	if err := only.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	requireTold(t, d, "machine "+thisMachine, "note n")
}

func storedKey(t *testing.T, d *db.DB) string {
	t.Helper()
	raw, ok, err := d.Private().SecretGet(db.ClientKey)
	if err != nil || !ok {
		t.Fatalf("the stored key: %t, %v", ok, err)
	}
	pair, err := keys.ParsePrivate(raw)
	if err != nil {
		t.Fatalf("the stored key: %v", err)
	}
	return keys.MarshalPublic(pair.Public, "")
}

// TestAReplacedKeyEndsTheList replaces the key while another handle still has the old one.
// The list ends where it is, both handles go on in one new list, and the old one can still
// be checked with its own key.
func TestAReplacedKeyEndsTheList(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stores")
	d := openMachine(t, dir)
	first := storedKey(t, d)
	putSetting(t, d, "a", `1`)
	if err := (db.SecretStore{DB: d}.SecretDelete(db.ClientKey)); err != nil {
		t.Fatal(err)
	}
	second := openMachine(t, dir)
	key := storedKey(t, second)
	if key == first {
		t.Fatal("the new key is the old one")
	}
	putSetting(t, d, "b", `1`) // the old key still fits the list
	putSetting(t, second, "c", `1`)
	putSetting(t, d, "e", `1`)
	putSetting(t, second, "f", `1`)
	requireTold(t, d, "machine "+thisMachine, "setting c", "setting e", "setting f")

	heads, err := d.ListHeads()
	if err != nil || len(heads) != 2 {
		t.Fatalf("heads = %+v, %v, want two lists", heads, err)
	}
	numbers := map[string]int64{}
	for _, h := range heads {
		numbers[h.PublicKey] = h.Number
	}
	if numbers[first] != 3 || numbers[key] != 4 {
		t.Errorf("the lists end at %d and %d, want 3 and 4", numbers[first], numbers[key])
	}
	var ends int64
	if err := dbtest.RawOpen(t, db.SharedPath(dir)).QueryRow(`SELECT ends_at FROM list WHERE public_key = ?`, first).Scan(&ends); err != nil || ends != 3 {
		t.Errorf("the old list ends at %d, %v, want 3", ends, err)
	}
}

// TestAKeyThatCannotBeRead pins that the stores still open, so that the command which
// replaces the key can run, and that no change is made without its entry meanwhile.
func TestAKeyThatCannotBeRead(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stores")
	d := openMachine(t, dir)
	if err := (db.SecretStore{DB: d}.SecretPut(db.ClientKey, []byte("no key"), listedAt)); err != nil {
		t.Fatal(err)
	}
	broken := openMachine(t, dir)
	put := func() error {
		return broken.Tx(func(tx *db.Tx) error {
			return tx.SettingPut(db.Setting{Key: "a", Value: json.RawMessage(`1`), Machine: thisMachine})
		})
	}
	if err := put(); err == nil || !strings.Contains(err.Error(), "config secret rm client.key") {
		t.Errorf("a change = %v, want the command that helps", err)
	}
	if err := (db.SecretStore{DB: broken}.SecretDelete(db.ClientKey)); err != nil {
		t.Fatal(err)
	}
	if err := put(); err == nil || !strings.Contains(err.Error(), "was removed") {
		t.Errorf("a change without a key = %v, want it refused", err)
	}
	openMachine(t, dir) // makes a new one
	if err := put(); err != nil {
		t.Errorf("a change after that: %v", err)
	}
	requireTold(t, broken, "machine "+thisMachine, "setting a")
}

// TestANewNameIsTold pins the entry of this machine's name: none for the name it has, one
// for another, and none for another machine's.
func TestANewNameIsTold(t *testing.T) {
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	if _, err := d.ListOpen(listedAt); err != nil {
		t.Fatal(err)
	}
	for _, in := range [][2]string{{thisMachine, "laptop"}, {"01OTHER", "zen"}, {thisMachine, "desk"}} {
		write(t, d, func(tx *db.Tx) error { return tx.InstallationTouch(in[0], in[1], listedAt) })
	}
	requireTold(t, d, "machine "+thisMachine, "machine "+thisMachine)
	var names []string
	for _, e := range dbtest.Entries(t, d) {
		var m entry.Machine
		if err := json.Unmarshal(e.Value, &m); err != nil {
			t.Fatal(err)
		}
		if m.PublicKey != storedKey(t, d) || m.State != entry.MachinePresent {
			t.Errorf("machine = %+v", m)
		}
		names = append(names, m.Name)
	}
	if !slices.Equal(names, []string{"laptop", "desk"}) {
		t.Errorf("names = %v", names)
	}
}
