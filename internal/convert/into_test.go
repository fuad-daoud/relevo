package convert

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/store"
)

// besides is onDisk without the new folder.
func besides(t *testing.T, root string) map[string]string {
	t.Helper()
	found := onDisk(t, root)
	maps.DeleteFunc(found, func(name, _ string) bool { return strings.HasPrefix(name[1:], ".stores.building-") })
	return found
}

func TestConvertingChangesNoOldFile(t *testing.T) {
	for name, shape := range map[string]func(*oldfixture.Spec){
		"two files":   func(*oldfixture.Spec) {},
		"full wal":    func(s *oldfixture.Spec) { s.KeepWAL = true },
		"never split": func(s *oldfixture.Spec) { s.NotSplit = true },
		"no local file": func(s *oldfixture.Spec) {
			s.NoLocalFile = true
			for _, r := range s.Local {
				if r.Table != "transcript" || r.Values["id"] != "tl-5" { // that one is in both
					s.Shared = append(s.Shared, r)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			spec := everything(t)
			shape(&spec)
			root := fixture(t, spec)
			if spec.KeepWAL {
				// A -shm another process left is no more ours than the rest.
				if err := os.WriteFile(filepath.Join(root, "relevo.db-shm"), []byte("not an index"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before := besides(t, root)
			dir, rep := mustConvert(t, root)
			if after := besides(t, root); !maps.Equal(before, after) {
				t.Errorf("the old files are\n%v\nwant\n%v", after, before)
			}
			// The same whichever file the rows were in.
			if rep.Counts["bindings"] != 23 || rep.Counts["files"] != 35 {
				t.Errorf("converted %d bindings and %d files", rep.Counts["bindings"], rep.Counts["files"])
			}
			if n := rep.Changed[changeFiner]; n != 1 {
				t.Errorf("%d times were cut", n)
			}
			for _, side := range []string{"-wal", "-shm"} {
				if _, err := os.Stat(db.SharedPath(dir) + side); err == nil {
					t.Errorf("the new file still needs its %s", side)
				}
			}
		})
	}
}

// openProduct puts converted stores where they belong and opens them as relevo does.
func openProduct(t *testing.T, root, dir string) (*db.DB, *store.Store) {
	t.Helper()
	if err := os.Rename(dir, db.StoresDir(root)); err != nil {
		t.Fatal(err)
	}
	d, err := store.OpenStores(root, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, store.NewShared(root, "", d)
}

// What relevo itself reads from converted stores is the last word on whether they
// are any good.
func TestRelevoReadsWhatWasConverted(t *testing.T) {
	root := fixture(t, everything(t))
	dir, _ := mustConvert(t, root)
	d, s := openProduct(t, root, dir)

	live, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range live {
		names = append(names, b.Name)
	}
	slices.Sort(names)
	// A client's binding is in its own list.
	if want := []string{"alone", "api", "bare", "full", "halted", "late", "latin", "moved", "older", "twin", "words"}; !slices.Equal(names, want) {
		t.Errorf("live: %v, want %v", names, want)
	}
	full, err := s.Load("full")
	if err != nil {
		t.Fatal(err)
	}
	if full.Builder.PID != 4242 || full.Builder.StreamOffset != 99 || full.BuilderCandidate != "sonnet" || full.Worktree != "/w/full" ||
		full.Feature != "stores" || full.Role != "builder" || full.Progress.Tree != "t1" || full.Progress.CPUTicks != 80 {
		t.Errorf("the binding is %+v", full)
	}
	log, err := s.ReadLog("full")
	if err != nil || len(log) < 8 || log[0].Payload != "a <b> & c" {
		t.Errorf("its log is %+v, %v", log, err)
	}
	rounds, err := d.Rounds("rec-full")
	if err != nil || len(rounds) != 4 || rounds[0].CostUSD == nil || *rounds[0].CostUSD != 0.1 {
		t.Errorf("its rounds are %+v, %v", rounds, err)
	}
	for name, want := range map[string]string{"001-plan.md": "the prompt", "001-report.md": "the report", "001-report.history.md": "not what the row holds",
		"001-report.history2.md": "another report", "004-report.md": "where the runner put it",
		"004-report.history.md": "beside the folder for output", "002-reader/out/deep.md": "in a folder"} {
		if body, ok, err := s.ArchivedFile("rec-full", name); err != nil || !ok || string(body) != want {
			t.Errorf("%s is %q, %v, %v; want %q", name, body, ok, err, want)
		}
	}
	set, err := config.Open(d).Load()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(set.Candidates.Names(), []string{"gpt", "sonnet"}) || len(set.Accounts) != 2 {
		t.Errorf("the settings are %v and %+v", set.Candidates.Names(), set.Accounts)
	}
	for _, a := range set.Accounts {
		if !strings.HasPrefix(a.ConfigDir, "/home/somebody/.claude-") {
			t.Errorf("account %s lost its directory: %+v", a.Name, a)
		}
	}
	if limits, err := d.Limits(""); err != nil || len(limits) != 3 {
		t.Errorf("the limits are %+v, %v", limits, err)
	}
	chain, err := s.Chain("chain")
	if err != nil || chain.ID != "ch-1" {
		t.Errorf("the chain is %+v, %v", chain, err)
	}
}

// The shared database is sent to other machines. Nothing that names a place or a
// secret of this one may be in what they take as settings, limits or documents.
func TestNothingOfThisMachineIsInTheSharedHalf(t *testing.T) {
	root := fixture(t, everything(t))
	dir, _ := mustConvert(t, root)
	pool, err := db.OpenRaw(db.SharedPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	for _, what := range []string{`SELECT value AS text FROM setting`, `SELECT value AS text FROM usage_limit`, `SELECT note AS text FROM usage_limit_event`,
		`SELECT doc AS text FROM binding`, `SELECT value AS text FROM entry`} {
		rows, err := query(context.Background(), pool, what)
		if err != nil || len(rows) == 0 {
			t.Fatalf("%s: %v, %v", what, rows, err)
		}
		for _, row := range rows {
			for _, place := range []string{workDir, aSecret, "/home/somebody", `"listen"`, "/w/app/.git", `"pid"`} {
				if strings.Contains(row.text("text"), place) {
					t.Errorf("%s holds %q", what, place)
				}
			}
		}
	}
}

func TestNoReportHoldsAValue(t *testing.T) {
	const value = "open-sesame"
	spec := everything(t)
	spec.Local = append(spec.Local, row("secret", fieldz{"name": "api.key", "value": []byte(value), "updated_at": later(0)}))
	_, rep, err := convertTo(t, fixture(t, spec), nil, func(t testing.TB, dir string) {
		change(t, db.PrivatePath(dir), `UPDATE secret SET value = 'other' WHERE name = 'api.key'`)
	})
	if !errors.Is(err, ErrDifferent) {
		t.Fatalf("convert: %v", err)
	}
	var out bytes.Buffer
	if err := rep.Write(&out); err != nil {
		t.Fatal(err)
	}
	if text := out.String() + err.Error(); !strings.Contains(text, "secret api.key: value") || strings.Contains(text, value) || strings.Contains(text, aSecret) {
		t.Errorf("the report says:\n%s", text)
	}
}

// What no rule speaks of stops the conversion and is named. Leaving it out, or
// guessing, would lose it.
func TestConvertStopsAtWhatItDoesNotKnow(t *testing.T) {
	kv := func(key, value string) oldfixture.Row {
		return row("kv", fieldz{"key": key, "value_json": value, "updated_at": later(0)})
	}
	entry := func(text string) []oldfixture.Row {
		return []oldfixture.Row{row("binding_event", fieldz{"record_id": "rec", "seq": 1, "round": 1, "kind": "report", "ts": later(0), "entry_json": text}),
			row("binding_record", fieldz{"id": "rec", "name": "x", "state": "active", "record_json": `{"name":"x","state":"active"}`, "created_at": later(0), "updated_at": later(0)})}
	}
	chain := func(set fieldz) []oldfixture.Row {
		values := fieldz{"id": "ch", "name": "c", "state": "done", "created_at": later(0), "updated_at": later(0)}
		maps.Copy(values, set)
		return []oldfixture.Row{row("chains", values)}
	}
	for name, tc := range map[string]struct {
		rows []oldfixture.Row
		want string
	}{
		"half an entry":    {entry(`{"round":`), "entry 1"},
		"an entry's time":  {entry(`{"round":1,"admitted_at":"noon"}`), "entry 1"},
		"a chain":          {chain(fieldz{"settings": "{"}), "chain ch"},
		"a chain's time":   {chain(fieldz{"created_at": "noon"}), "chain"},
		"a clock's number": {[]oldfixture.Row{kv("sync.hybrid_clock.v1", `7`)}, "sync.hybrid_clock.v1"},
		"a policy":         {[]oldfixture.Row{row("config_doc", fieldz{"name": "policy", "body": `[1]`, "updated_at": later(0)})}, "policy"},
		"a history":        {[]oldfixture.Row{kv("availability.history", `{"events":7}`)}, "availability"},
		"an entry":         {entry("[]"), "entry 1"},
		"a document":       {[]oldfixture.Row{row("binding_record", fieldz{"id": "rec", "name": "x", "state": "active", "record_json": `{"name":7}`, "created_at": later(0), "updated_at": later(0)})}, "rec"},
		"when one was made": {[]oldfixture.Row{row("binding_record", fieldz{"id": "rec", "name": "x", "state": "active", "record_json": `{"name":"x","state":"active"}`,
			"created_at": "noon", "updated_at": later(0)})}, "binding rec: when it was made"},
		"a patch":         {[]oldfixture.Row{row("config_local", fieldz{"key": "policy", "patch": "[1]", "updated_at": later(0)})}, "the patch is no object"},
		"an id":           {[]oldfixture.Row{row("availability_event", fieldz{"id": nil, "at_ms": 1, "kind": "cleared"})}, "has no id"},
		"a kv key":        {[]oldfixture.Row{kv("who.knows", `1`)}, "who.knows"},
		"a stamp":         {[]oldfixture.Row{row("config_write_stamp", fieldz{"key": "policy/x", "stamp": "no number"})}, "policy/x"},
		"a clock":         {[]oldfixture.Row{kv("sync.hybrid_clock.v1", `"x"`)}, "sync.hybrid_clock.v1"},
		"a time":          {[]oldfixture.Row{row("secret", fieldz{"name": "a", "value": []byte("b"), "updated_at": "yesterday"})}, "secret"},
		"a ledger":        {[]oldfixture.Row{kv("ledger", `{"entries":[{"kind":7}]}`)}, "ledger"},
		"a section":       {[]oldfixture.Row{row("config_doc", fieldz{"name": "candidates", "body": `{"no":"list"}`, "updated_at": later(0)})}, "candidates"},
		"a chain's parts": {[]oldfixture.Row{row("chain_event", fieldz{"chain_id": "gone", "seq": 1, "ts": later(0), "phase": "build", "step": "send", "event": "{}", "action": "{}"})}, "chain_event"},
		"a file": {[]oldfixture.Row{row("round_file", fieldz{"record_id": "gone", "name": "001-report.md", "round": 1, "body": []byte("x"), "bytes": 1,
			"sha256": "x", "mtime": later(0)})}, "gone"},
		"an artifact":  {[]oldfixture.Row{row("artifact", fieldz{"id": "ar", "round_id": "gone", "kind": "report", "text": "x", "bytes": 1, "captured_at": later(0)})}, "ar"},
		"a transcript": {[]oldfixture.Row{row("transcript", fieldz{"id": "tl", "owner_kind": "round", "owner_id": "gone", "seq": 1, "record_json": "x"})}, "gone"},
		"an event":     {[]oldfixture.Row{row("binding_event", fieldz{"record_id": "gone", "seq": 1, "round": 1, "kind": "report", "ts": later(0), "entry_json": "{}"})}, "gone"},
	} {
		t.Run(name, func(t *testing.T) {
			root := fixture(t, oldfixture.Spec{Shared: tc.rows})
			before := besides(t, root)
			dir, _, err := convertTo(t, root, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("convert = %v, which does not name %q", err, tc.want)
			}
			if after := besides(t, root); !maps.Equal(before, after) {
				t.Errorf("the old files are\n%v\nwant\n%v", after, before)
			}
			if marked(t, dir) {
				t.Error("the stores are marked as whole")
			}
		})
	}
}

// marked reports whether the stores in dir say they are whole.
func marked(t *testing.T, dir string) bool {
	t.Helper()
	if _, err := os.Stat(db.SharedPath(dir)); err != nil {
		return false
	}
	pool, err := db.OpenRaw(db.SharedPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	rows, err := query(context.Background(), pool, `SELECT * FROM store_meta WHERE key IN (?, ?)`, convertedAtKey, convertedFromKey)
	if err != nil {
		t.Fatal(err)
	}
	return len(rows) == 2
}

func TestAStepThatFailsEndsTheConversionThere(t *testing.T) {
	stop := errors.New("stop")
	for at, step := range []string{StepBuilt, StepCompared, StepListed, StepFinished} {
		var seen []string
		dir, _, err := convertTo(t, released(t), func(name string) error {
			seen = append(seen, name)
			if name == step {
				return stop
			}
			return nil
		})
		if !errors.Is(err, stop) || len(seen) != at+1 || marked(t, dir) != (step == StepFinished) {
			t.Errorf("stopped at %s: %v after %v, marked %v", step, err, seen, marked(t, dir))
		}
	}
}

// An old version that writes while its data is converted would lose that write.
func TestAWriteToTheOldDataMeanwhileIsNoticed(t *testing.T) {
	root := released(t)
	dir, _, err := convertTo(t, root, func(step string) error {
		if step == StepCompared {
			if err := os.WriteFile(filepath.Join(root, "relevo.db-wal"), []byte("more"), 0o600); err != nil {
				return err
			}
		}
		return nil
	})
	if !errors.Is(err, errOldChanged) || marked(t, dir) {
		t.Errorf("convert = %v", err)
	}
}

// One byte is changed, and the file keeps its length and its time. Only the hash of it
// tells.
func TestAChangeOnlyTheHashTellsIsNoticed(t *testing.T) {
	root := released(t)
	path := filepath.Join(root, "relevo.db")
	dir, _, err := convertTo(t, root, func(step string) error {
		if step != StepCompared {
			return nil
		}
		was, err := os.Stat(path)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		last := make([]byte, 1)
		_, err = f.ReadAt(last, was.Size()-1)
		if err == nil {
			_, err = f.WriteAt([]byte{last[0] ^ 1}, was.Size()-1)
		}
		return errors.Join(err, f.Close(), os.Chtimes(path, was.ModTime(), was.ModTime()))
	})
	if !errors.Is(err, errOldChanged) || marked(t, dir) {
		t.Errorf("convert = %v", err)
	}
}

func TestIntoRefusesANameABindingCanHave(t *testing.T) {
	root := released(t)
	if _, err := Into(context.Background(), Options{Root: root}, filepath.Join(root, "stores.building-1")); err == nil || !strings.Contains(err.Error(), "dot") {
		t.Errorf("Into = %v", err)
	}
	dir := filepath.Join(root, ".stores.building-1")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Into(context.Background(), Options{Root: root}, dir); !errors.Is(err, os.ErrExist) {
		t.Errorf("Into a folder that is there = %v", err)
	}
}

func TestAFullDiskIsSaidInOneSentence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "x.db")
	pool, err := db.OpenRaw(dir)
	if err == nil {
		pool.SetMaxOpenConns(1)
		for _, statement := range []string{`CREATE TABLE t (a)`, `PRAGMA max_page_count = 3`, `INSERT INTO t VALUES (zeroblob(1000000))`} {
			if _, err = pool.Exec(statement); err != nil {
				break
			}
		}
		_ = pool.Close()
	}
	room := func(n uint64, err error) func(string) (uint64, error) {
		return func(string) (uint64, error) { return n, err }
	}
	growing := fmt.Errorf("write the new stores: %w", codedError(4874)) // the index of a log could not grow
	for name, tc := range map[string]struct {
		free  func(string) (uint64, error)
		cause error
		full  bool
	}{
		"a database":               {room(1<<40, nil), err, true},
		"a file":                   {room(1<<40, nil), &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}, true},
		"an index, no room":        {room(20<<10, nil), growing, true},
		"an index, room enough":    {room(1<<30, nil), growing, false},
		"an index, nobody knows":   {room(0, errors.New("not measured")), growing, false},
		"another error, no room":   {room(0, nil), errOldChanged, false},
		"another code, no room":    {room(0, nil), codedError(5), false},
		"nothing wrong at no room": {room(0, nil), nil, false},
	} {
		got := Options{Free: tc.free}.told("/x/.stores", tc.cause)
		if errors.Is(got, errFull) != tc.full || !errors.Is(got, tc.cause) || got != nil && strings.Contains(got.Error(), "\n") {
			t.Errorf("%s is told as %v", name, got)
		}
	}
}

// codedError is an error as the SQLite driver gives them.
type codedError int

func (e codedError) Error() string { return fmt.Sprintf("disk I/O error (%d)", int(e)) }
func (e codedError) Code() int     { return int(e) }

// A frame the old version made is kept as it is: packing a big history again takes
// longer than everything else together.
func TestStoredFramesAreReused(t *testing.T) {
	frame := oldfixture.Zstd(t, bytes.Repeat([]byte("the same again "), 500))
	spec := oldfixture.Zen(t)
	spec.Shared = append(spec.Shared, row("round_file", fieldz{"record_id": "rec-api", "name": "001-big.md", "round": 1, "body": frame, "body_codec": codecZstd,
		"bytes": 7500, "sha256": "x", "mtime": later(0)}))
	dir, _ := mustConvert(t, fixture(t, spec))
	files := filestore.At(db.FilesDir(dir))
	found := false
	if err := files.Walk(func(hash string, _ int64) error {
		return filepath.WalkDir(db.FilesDir(dir), func(path string, e os.DirEntry, err error) error {
			if err == nil && e.Type().IsRegular() && strings.HasPrefix(e.Name(), hash) {
				body, readErr := os.ReadFile(path)
				found, err = found || bytes.Equal(body, frame), readErr
			}
			return err
		})
	}); err != nil || !found {
		t.Errorf("no stored file is the old frame: %v", err)
	}
}

// Files of a server with a state directory of its own would otherwise be left out
// without a word.
func TestAServerElsewhereIsNamed(t *testing.T) {
	for at, want := range map[string]bool{"/srv/relevo/serve": true, "": false} {
		root := t.TempDir()
		if at == "" {
			at = filepath.Join(root, "serve")
		}
		oldfixture.Build(t, root, oldfixture.Spec{Local: []oldfixture.Row{row("kv", fieldz{"key": serverPointer, "updated_at": later(0),
			"value_json": jsonText(t, fieldz{"root": at, "pid": 1})})}})
		_, rep := mustConvert(t, root)
		if got := slices.ContainsFunc(rep.Notes, func(n string) bool { return strings.Contains(n, at) }); got != want {
			t.Errorf("a server in %s: notes %v", at, rep.Notes)
		}
	}
}
