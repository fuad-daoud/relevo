package db

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// bothFiles names the two databases of the stores folder at dir.
func bothFiles(dir string) []string { return []string{SharedPath(dir), PrivatePath(dir)} }

// TestOpenMakesBothFiles pins what a fresh folder ends up as: both databases,
// each with its settings on, its format and its own tables.
func TestOpenMakesBothFiles(t *testing.T) {
	dir := StoresDir(filepath.Join(t.TempDir(), "state"))
	d := directOpen(t, dir, Options{Machine: "m1", Label: "laptop"})
	for _, file := range []struct {
		name string
		d    *DB
		has  string
		not  string
	}{{"shared", d, "binding_record", "secret"}, {"private", d.Private(), "secret", "binding_record"}} {
		for pragma, want := range map[string]string{
			"user_version": "1", "journal_mode": "wal", "synchronous": "2", "foreign_keys": "1", "busy_timeout": "5000",
		} {
			var got string
			if err := file.d.sqlDB.QueryRow(`PRAGMA ` + pragma).Scan(&got); err != nil || got != want {
				t.Errorf("%s: %s = %q, %v, want %s", file.name, pragma, got, err, want)
			}
		}
		tables := queryStrings(t, file.d, `SELECT name FROM sqlite_master WHERE type = 'table'`)
		if !slices.Contains(tables, file.has) || slices.Contains(tables, file.not) {
			t.Errorf("%s holds %v, want %s in it and %s not", file.name, tables, file.has, file.not)
		}
	}
	list, err := d.InstallationList()
	if err != nil || len(list) != 1 || list[0].ID != "m1" || list[0].Label != "laptop" {
		t.Errorf("InstallationList = %+v, %v, want the machine that made the files", list, err)
	}
	if d.Dir() != dir || d.Machine() != "m1" || d.Private().Private() != d.Private() {
		t.Errorf("handle = (%q, %q), want (%q, m1) and Private at rest on itself", d.Dir(), d.Machine(), dir)
	}
}

// TestNoForeignKeyLeavesItsFile pins that every table a key names is in the same
// database: SQLite cannot follow one into another file, and would refuse the
// insert.
func TestNoForeignKeyLeavesItsFile(t *testing.T) {
	d := openTestDB(t)
	keys := 0
	for name, file := range map[string]*DB{"shared": d, "private": d.Private()} {
		for _, ref := range queryStrings(t, file,
			`SELECT m.name || ' ' || k."table" FROM sqlite_master m, pragma_foreign_key_list(m.name) k WHERE m.type = 'table'`) {
			keys++
			from, to, _ := strings.Cut(ref, " ")
			if got := queryStrings(t, file, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = '`+to+`'`); len(got) != 1 {
				t.Errorf("%s: %s has a key on %s, which is not in this file", name, from, to)
			}
		}
	}
	if keys == 0 {
		t.Error("no foreign key found, so nothing was checked")
	}
}

// TestOpenAgainChangesNothing pins that a finished folder is opened without a
// write: what is stored stays, and an open never waits for whoever is writing.
func TestOpenAgainChangesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stores")
	first := directOpen(t, dir, Options{})
	if err := errors.Join(SecretStore{DB: first}.SecretPut("k", []byte("value"), time.Now()), first.Tx(func(tx *Tx) error { return tx.MetaPut("k", "v") })); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for _, path := range bothFiles(dir) {
		defer holdWriteSlot(t, path)()
	}
	again, err := Open(dir, Options{Busy: 100 * time.Millisecond})
	if err != nil {
		t.Fatalf("Open while both files are being written = %v, want it answered", err)
	}
	defer func() { _ = again.Close() }()
	if v, ok, err := again.MetaGet("k"); err != nil || !ok || v != "v" {
		t.Errorf("MetaGet after a second open = (%q, %v, %v), want v", v, ok, err)
	}
	if _, ok, err := again.SecretGet("k"); err != nil || !ok {
		t.Errorf("SecretGet after a second open = (%v, %v), want it there", ok, err)
	}
}

// TestOpenFinishesAFolderLeftHalfMade pins the crash windows of a first open:
// one file made and not the other, and a file created and still empty.
func TestOpenFinishesAFolderLeftHalfMade(t *testing.T) {
	for _, tc := range []struct {
		name string
		lose func(t *testing.T, dir string)
	}{
		{"the private file is missing", func(t *testing.T, dir string) {
			for _, suffix := range []string{"", "-wal", "-shm", ".lock"} {
				if err := os.Remove(PrivatePath(dir) + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
					t.Fatal(err)
				}
			}
		}},
		{"the private file is empty", func(t *testing.T, dir string) {
			if err := os.Truncate(PrivatePath(dir), 0); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "stores")
			d, err := Open(dir, Options{})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if err := d.Tx(func(tx *Tx) error { return tx.MetaPut("k", "v") }); err != nil {
				t.Fatalf("MetaPut: %v", err)
			}
			if err := d.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			tc.lose(t, dir)

			if _, err := Open(dir, Options{ReadOnly: true}); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("read-only Open of a half-made folder = %v, want it absent", err)
			}
			again := directOpen(t, dir, Options{})
			if _, ok, err := again.MetaGet("k"); err != nil || !ok {
				t.Errorf("the finished file lost its row: %v, %v", ok, err)
			}
			if err := again.KVPut("k", []byte(`1`)); err != nil {
				t.Errorf("the file made again takes no write: %v", err)
			}
		})
	}
}

// TestOpenRefusesANewerFormat pins that neither file is opened, read or written
// when a newer relevo made it, for reading and for writing alike.
func TestOpenRefusesANewerFormat(t *testing.T) {
	for i, name := range []string{"shared", "private"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "stores")
			d, err := Open(dir, Options{})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			_ = d.Close()
			path := bothFiles(dir)[i]
			setFormat(t, path, Format+1)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range []Options{{}, {ReadOnly: true}} {
				if _, err := Open(dir, o); !errors.Is(err, ErrNewerFormat) || !strings.Contains(err.Error(), path) {
					t.Errorf("Open(%+v) = %v, want ErrNewerFormat naming %s", o, err, path)
				}
			}
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
				t.Errorf("the refused file changed (%v)", err)
			}
		})
	}
}

// TestTxRefusesAFormatThatMovedOn pins the same for a file another process moved
// on after this handle opened it: each process opens the files itself, so a
// verb of a newer relevo does that under a daemon that still runs the old one.
func TestTxRefusesAFormatThatMovedOn(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stores")
	d := directOpen(t, dir, Options{})
	if err := d.KVPut("before", []byte(`1`)); err != nil {
		t.Fatalf("KVPut: %v", err)
	}
	setFormat(t, PrivatePath(dir), 9999)

	ran := false
	err := d.Private().Tx(func(tx *Tx) error {
		ran = true
		return tx.KVPut("after", []byte(`1`))
	})
	if !errors.Is(err, ErrNewerFormat) || !strings.Contains(err.Error(), "9999") {
		t.Errorf("Tx after the file moved on = %v, want ErrNewerFormat naming format 9999", err)
	}
	if ran {
		t.Error("fn ran on a format this binary does not know")
	}
	if _, ok, err := d.KVGet("before"); err != nil || !ok {
		t.Errorf("a read after the file moved on = %v, %v, want it answered", ok, err)
	}
	requirePooledConnBegins(t, d)
	requireTurnFree(t, PrivatePath(dir))
}

// TestOpenRefusesAForeignFile pins that a file with tables and no format is
// another program's, and is not given relevo's tables or its format.
func TestOpenRefusesAForeignFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stores")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := OpenRaw(SharedPath(dir))
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE repo (theirs TEXT)`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_ = raw.Close()
	if _, err := Open(dir, Options{}); !errors.Is(err, ErrOpen) {
		t.Fatalf("Open of a foreign file = %v, want ErrOpen", err)
	}
	raw, err = OpenRaw(SharedPath(dir))
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	defer func() { _ = raw.Close() }()
	var tables, format int
	if err := raw.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&tables); err != nil || tables != 1 {
		t.Errorf("the file holds %d objects, %v, want its own one", tables, err)
	}
	if err := raw.QueryRow(`PRAGMA user_version`).Scan(&format); err != nil || format != 0 {
		t.Errorf("format = %d, %v, want none", format, err)
	}
}

// TestOpenStopsAtAnOlderRelevosData pins the one check that keeps a person's
// data in sight: beside an older relevo's database nothing is made, opened or
// changed. The old file is no database at all, so opening it would show.
func TestOpenStopsAtAnOlderRelevosData(t *testing.T) {
	const old = "not a database, so nothing here may open it"
	for _, tc := range []struct {
		name string
		make func(t *testing.T, root string)
		want error
	}{
		{"no stores", func(*testing.T, string) {}, ErrConvertFirst},
		{"an empty stores folder", func(t *testing.T, root string) {
			if err := os.Mkdir(StoresDir(root), 0o700); err != nil {
				t.Fatal(err)
			}
		}, ErrConvertFirst},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, oldFile), []byte(old), 0o600); err != nil {
				t.Fatal(err)
			}
			tc.make(t, root)
			before := listTree(t, root)
			for _, o := range []Options{{}, {ReadOnly: true}} {
				if _, err := Open(StoresDir(root), o); !errors.Is(err, tc.want) {
					t.Errorf("Open(%+v) = %v, want %v", o, err, tc.want)
				}
			}
			if after := listTree(t, root); !slices.Equal(before, after) {
				t.Errorf("the root changed from %v to %v", before, after)
			}
		})
	}

	t.Run("converted", func(t *testing.T) {
		root := t.TempDir()
		d, err := Open(StoresDir(root), Options{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		_ = d.Close()
		path := filepath.Join(root, oldFile)
		if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
			t.Fatal(err)
		}
		directOpen(t, StoresDir(root), Options{})
		if got, err := os.ReadFile(path); err != nil || string(got) != old {
			t.Errorf("the old file reads %q, %v, want it untouched", got, err)
		}
	})

	t.Run("a folder the converter builds in", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, oldFile), []byte(old), 0o600); err != nil {
			t.Fatal(err)
		}
		building := filepath.Join(root, storesFolder+".building-1")
		if err := os.Mkdir(building, 0o700); err != nil {
			t.Fatal(err)
		}
		directOpen(t, building, Options{})
	})

	t.Run("a root that cannot be read", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := CheckConverted(StoresDir(file)); err == nil || errors.Is(err, ErrConvertFirst) {
			t.Errorf("CheckConverted under a file = %v, want the failure itself", err)
		}
	})
}

// listTree is every path under root with its size and mode.
func listTree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		size := info.Size()
		if e.IsDir() {
			size = 0
		}
		out = append(out, strings.TrimPrefix(path, root)+" "+info.Mode().String()+" "+time.Duration(size).String()+" "+info.ModTime().String())
		return nil
	})
	if err != nil {
		t.Fatalf("list %s: %v", root, err)
	}
	return out
}

// TestReadOnlyOpenMakesNothing pins that a reader never creates the stores.
func TestReadOnlyOpenMakesNothing(t *testing.T) {
	root := t.TempDir()
	if _, err := Open(StoresDir(root), Options{ReadOnly: true}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("read-only Open of nothing = %v, want ErrNotExist", err)
	}
	if left := listTree(t, root); len(left) != 1 {
		t.Errorf("a read-only open left %v", left)
	}
}

// recordCreateMode replaces the createFile seam with one that records the mode
// each file is created with, before the post-hoc chmod can mask it. The test that
// calls it must not call t.Parallel, or a sibling could create a file through the
// same seam.
func recordCreateMode(t *testing.T) map[string]os.FileMode {
	t.Helper()
	orig := createFile
	modes := map[string]os.FileMode{}
	createFile = func(path string) error {
		if err := orig(path); err != nil {
			return err
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		modes[path] = info.Mode().Perm()
		return nil
	}
	t.Cleanup(func() { createFile = orig })
	return modes
}

// TestOpenCreatesPrivateFiles pins the creation window: each database is created
// owner-only before sqlite sees it, so it and the -wal and -shm siblings sqlite
// derives from its mode are never world-readable, even for the instant before
// the post-hoc chmod. The creation mode is read through the seam because that
// chmod runs immediately after.
func TestOpenCreatesPrivateFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stores")
	recorded := recordCreateMode(t)
	directOpen(t, dir, Options{})
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the folder is %v, %v, want 700", info, err)
	}
	for _, path := range bothFiles(dir) {
		if got := recorded[path]; got != 0o600 {
			t.Errorf("%s created with mode %o, want 600", filepath.Base(path), got)
		}
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", filepath.Base(p), err)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Errorf("%s mode = %o, want 600", filepath.Base(p), perm)
			}
		}
	}
}

// TestOpenPathWithHashOrQuestionUsesThatFile pins that a path containing a `#`
// or a `?` is escaped inside the `file:` DSN, so Open touches that exact file and
// never the truncated prefix a bare path would resolve to.
func TestOpenPathWithHashOrQuestionUsesThatFile(t *testing.T) {
	for _, name := range []string{"a#b", "a?b"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, name, "stores")
			directOpen(t, dir, Options{})
			directOpen(t, dir, Options{ReadOnly: true})
			if _, err := os.Stat(filepath.Join(root, "a")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the truncated prefix exists (stat err = %v)", err)
			}
			if _, err := os.Stat(SharedPath(dir)); err != nil {
				t.Errorf("the named file is not there: %v", err)
			}
		})
	}
}

// TestAWriteOfTheWrongFileFails pins that each transaction knows its own tables
// only, so a write sent to the wrong database is an error and never a second
// place for the same fact.
func TestAWriteOfTheWrongFileFails(t *testing.T) {
	d := openTestDB(t)
	for name, err := range map[string]error{
		"a secret in shared":    d.Tx(func(tx *Tx) error { return tx.SecretPut("k", nil, time.Now()) }),
		"a kv row in shared":    d.Tx(func(tx *Tx) error { return tx.KVPut("k", []byte(`1`)) }),
		"the clock in private":  d.Private().Tx(func(tx *Tx) error { return tx.Clock().Put("1") }),
		"the ledger in private": d.Private().Tx(func(tx *Tx) error { return tx.KVPut("ledger", []byte(`{}`)) }),
	} {
		if err == nil || !strings.Contains(err.Error(), "no such table") {
			t.Errorf("%s = %v, want no such table", name, err)
		}
	}
}

// TestLedgersAreKeptWithTheirStamps pins where the two usage-limit ledgers are:
// in the shared database under their own names, whichever handle is asked, and
// not among the kv rows.
func TestLedgersAreKeptWithTheirStamps(t *testing.T) {
	d := openTestDB(t)
	for _, key := range []string{"ledger", "serve.ledger"} {
		if err := d.KVPut(key, []byte(`{"a":1}`)); err != nil {
			t.Fatalf("KVPut %s: %v", key, err)
		}
		if v, ok, err := d.MetaGet(key); err != nil || !ok || v != `{"a":1}` {
			t.Errorf("store_meta %s = (%q, %v, %v), want the document", key, v, ok, err)
		}
		if v, ok, err := d.KVGet(key); err != nil || !ok || string(v) != `{"a":1}` {
			t.Errorf("KVGet %s = (%q, %v, %v), want the document", key, v, ok, err)
		}
	}
	if keys, err := d.KVKeys(""); err != nil || len(keys) != 0 {
		t.Errorf("KVKeys = %v, %v, want none", keys, err)
	}
	if err := d.KVPut("ledger", []byte(`{`)); !errors.Is(err, ErrInvalid) {
		t.Errorf("KVPut of broken JSON = %v, want ErrInvalid", err)
	}
	if err := d.KVDelete("ledger"); err != nil {
		t.Fatalf("KVDelete: %v", err)
	}
	if _, ok, err := d.KVGet("ledger"); err != nil || ok {
		t.Errorf("KVGet after the delete = %v, %v, want absent", ok, err)
	}
	if _, ok, err := d.KVGet("serve.ledger"); err != nil || !ok {
		t.Errorf("the other ledger = %v, %v, want it kept", ok, err)
	}
}
