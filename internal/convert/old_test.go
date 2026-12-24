package convert

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/store"
)

// readerEnv turns the test binary into a process that opens the old databases
// of the named folder, reads, says so and waits to be killed.
const readerEnv = "RELEVO_CONVERT_TEST_READ"

// openerEnv turns it into one that opens and closes them openerTurns times.
const (
	openerEnv   = "RELEVO_CONVERT_TEST_OPEN"
	openerTurns = 50
)

func TestMain(m *testing.M) {
	if code, played := playChild(); played {
		os.Exit(code)
	}
	if root := os.Getenv(readerEnv); root != "" {
		if _, err := readEverything(root); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		r, err := openOld(context.Background(), root)
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		fmt.Println("reading", r.shadow.dir)
		// Its input ends when the test does, however that ends.
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	if root := os.Getenv(openerEnv); root != "" {
		for range openerTurns {
			r, err := openOld(context.Background(), root)
			if err != nil {
				fmt.Println(err)
				os.Exit(1)
			}
			r.close()
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func mustOpen(t *testing.T, root string) *oldReader {
	t.Helper()
	r, err := openOld(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.close)
	return r
}

// rowsOf returns what each hands out for table.
func rowsOf(t *testing.T, r *oldReader, table string) ([]oldRow, oldCount) {
	t.Helper()
	var rows []oldRow
	count, err := r.each(context.Background(), table, func(row oldRow) error {
		rows = append(rows, row)
		return nil
	})
	if err != nil {
		t.Fatalf("%s: %v", table, err)
	}
	return rows, count
}

// readEverything opens root, reads every table and closes again.
func readEverything(root string) (map[string]int, error) {
	r, err := openOld(context.Background(), root)
	if err != nil {
		return nil, err
	}
	defer r.close()
	read := map[string]int{}
	for _, table := range oldTables {
		if _, err := r.each(context.Background(), table.name, func(oldRow) error {
			read[table.name]++
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return read, r.unchanged()
}

// onDisk describes every file below root by everything a reader could change,
// and names the folders. A folder's time changes with what is made in it.
func onDisk(t *testing.T, root string) map[string]string {
	t.Helper()
	found := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		if d.IsDir() {
			found[strings.TrimPrefix(path, root)] = "folder"
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		found[strings.TrimPrefix(path, root)] = fmt.Sprintf("%x %d %v %s", sha256.Sum256(body), len(body), fi.Mode(), fi.ModTime())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

// The old files are opened with nothing beside them, with an empty and a full
// -wal, and with a -shm somebody else left. None may be made, changed or
// removed, while they are open or after.
func TestReadingChangesNothingOnDisk(t *testing.T) {
	long := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, tc := range []struct {
		name  string
		spec  oldfixture.Spec
		extra map[string]string
	}{
		{name: "no sidecar"},
		{name: "empty wal", extra: map[string]string{"relevo.db-wal": "", "relevo-local.db-wal": ""}},
		{name: "full wal", spec: oldfixture.Spec{KeepWAL: true}},
		{name: "full wal and a shm", spec: oldfixture.Spec{KeepWAL: true}, extra: map[string]string{"relevo.db-shm": "not an index"}},
		{name: "no local file", spec: oldfixture.Spec{NoLocalFile: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			spec := oldfixture.Zen(t)
			spec.KeepWAL = tc.spec.KeepWAL
			if spec.NoLocalFile = tc.spec.NoLocalFile; spec.NoLocalFile {
				spec.Shared = append(spec.Shared, spec.Local...)
			}
			oldfixture.Build(t, root, spec)
			for name, body := range tc.extra {
				if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for name := range onDisk(t, root) {
				if err := os.Chtimes(filepath.Join(root, name), long, long); err != nil {
					t.Fatal(err)
				}
			}
			before := onDisk(t, root)

			r := mustOpen(t, root)
			if rows, _ := rowsOf(t, r, "binding_record"); len(rows) != 8 {
				t.Errorf("read %d records, want 8", len(rows))
			}
			during := onDisk(t, root)
			count := len(during)
			maps.DeleteFunc(during, func(name, _ string) bool { return strings.HasPrefix(name[1:], shadowPrefix) })
			if len(during) == count {
				t.Error("no reading folder is there while open")
			}
			if !maps.Equal(before, during) {
				t.Errorf("while open:\n%v\nwant\n%v", during, before)
			}
			if err := r.unchanged(); err != nil {
				t.Errorf("unchanged: %v", err)
			}
			r.close()
			if after := onDisk(t, root); !maps.Equal(before, after) {
				t.Errorf("after closing:\n%v\nwant\n%v", after, before)
			}
		})
	}
}

// v0.27.3 takes a -shm beside its database as a sign to convert it again, so
// neither a reader that closed nor one that was killed may leave one. What a
// killed one leaves is removed by the next, which must not touch what a live
// one still uses.
func TestNoShmIsLeftBehind(t *testing.T) {
	root := t.TempDir()
	oldfixture.Build(t, root, oldfixture.Zen(t))
	before := onDisk(t, root)

	child := exec.Command(os.Args[0])
	child.Env = append(os.Environ(), readerEnv+"="+root)
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := child.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	line, _ := bufio.NewReader(out).ReadString('\n')
	left, ok := strings.CutPrefix(strings.TrimSpace(line), "reading ")
	if !ok {
		t.Fatalf("the reader said %q", line)
	}

	mustOpen(t, root).close()
	if _, err := os.Stat(filepath.Join(left, "relevo.db")); err != nil {
		t.Errorf("a live reader lost its folder: %v", err)
	}

	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	for _, name := range []string{"relevo.db", "relevo-local.db"} {
		if _, err := os.Stat(filepath.Join(root, name+"-shm")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a killed reader left %s-shm: %v", name, err)
		}
	}
	if _, err := os.Stat(left); err != nil {
		t.Fatalf("the killed reader's folder is gone, so the next run proves nothing: %v", err)
	}
	mustOpen(t, root).close()
	if after := onDisk(t, root); !maps.Equal(before, after) {
		t.Errorf("after the next run:\n%v\nwant\n%v", after, before)
	}
}

// Rows a killed old process left in the -wal are as real as any.
func TestRowsInTheWALAreRead(t *testing.T) {
	root, plain := t.TempDir(), t.TempDir()
	spec := oldfixture.Zen(t)
	oldfixture.Build(t, plain, spec)
	spec.KeepWAL = true
	oldfixture.Build(t, root, spec)
	got, err := readEverything(root)
	if err != nil {
		t.Fatal(err)
	}
	want, err := readEverything(plain)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, want) || got["binding_event"] == 0 {
		t.Errorf("read %v from the -wal, want %v", got, want)
	}

	if err := os.Remove(filepath.Join(root, "relevo.db-wal")); err != nil {
		t.Fatal(err)
	}
	if got, err = readEverything(root); err != nil || got["binding_event"] != 0 {
		t.Errorf("without the -wal read %d events (%v), so the rows were not in it", got["binding_event"], err)
	}
}

// linkedOld builds the old databases in real and links each into root, with its
// full -wal where v0.27.3 keeps it: beside the name it was given, the link's.
func linkedOld(t *testing.T) (real, root string) {
	t.Helper()
	real, root = t.TempDir(), t.TempDir()
	spec := oldfixture.Zen(t)
	spec.KeepWAL = true
	oldfixture.Build(t, real, spec)
	for _, name := range []string{"relevo.db", "installation.json", "relevo-local.db"} {
		link(t, filepath.Join(real, name), filepath.Join(root, name))
	}
	for _, name := range []string{"relevo.db-wal", "relevo-local.db-wal"} {
		if err := os.Rename(filepath.Join(real, name), filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	return real, root
}

func link(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}

func TestOldDatabasesOpenReadsThroughASymlink(t *testing.T) {
	real, root := linkedOld(t)
	before, beside := onDisk(t, real), onDisk(t, root)
	r := mustOpen(t, root)
	if rows, _ := rowsOf(t, r, "binding_record"); len(rows) != 8 {
		t.Errorf("read %d records, want 8", len(rows))
	}
	if rows, _ := rowsOf(t, r, "secret"); len(rows) != 1 {
		t.Errorf("read %d secrets, want 1", len(rows))
	}
	// SQLite follows a link and writes beside the file it leads to.
	if during := onDisk(t, real); !maps.Equal(before, during) {
		t.Errorf("while open the real folder holds\n%v\nwant\n%v", during, before)
	}
	if err := r.unchanged(); err != nil {
		t.Errorf("unchanged: %v", err)
	}
	r.close()
	if after := onDisk(t, real); !maps.Equal(before, after) {
		t.Errorf("after closing the real folder holds\n%v\nwant\n%v", after, before)
	}
	if after := onDisk(t, root); !maps.Equal(beside, after) {
		t.Errorf("after closing the folder of the links holds\n%v\nwant\n%v", after, beside)
	}
}

// An old process writes beside the link, so that is where it is noticed. So is
// a link that now leads to another file.
func TestUnchangedWatchesBesideTheLink(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, real, root string){
		"a wal that grew": func(t *testing.T, _, root string) {
			appendTo(t, filepath.Join(root, "relevo.db-wal"), "more")
		},
		"a wal that appeared at the real file": func(t *testing.T, real, _ string) {
			overwrite("relevo.db-wal", "x")(t, real)
		},
		"a link that leads elsewhere": func(t *testing.T, real, root string) {
			copyFile(t, filepath.Join(real, "relevo.db"), filepath.Join(real, "other.db"))
			if err := os.Remove(filepath.Join(root, "relevo.db")); err != nil {
				t.Fatal(err)
			}
			link(t, filepath.Join(real, "other.db"), filepath.Join(root, "relevo.db"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			real, root := linkedOld(t)
			r := mustOpen(t, root)
			change(t, real, root)
			if err := r.unchanged(); !errors.Is(err, errOldChanged) {
				t.Errorf("err = %v, want %v", err, errOldChanged)
			}
		})
	}
}

// Rows in a -wal beside the real file are ones v0.27.3 never saw through the
// link. Neither reading them nor leaving them out is safe to do unasked.
func TestOpenRefusesAWALOnlyTheRealFileHas(t *testing.T) {
	for _, tc := range []struct {
		name, database string
		// alone takes the -wal beside the link away.
		alone bool
	}{
		{"both have one", "relevo.db", false},
		{"only the real file", "relevo.db", true},
		{"of the local file", "relevo-local.db", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			linked, root := linkedOld(t)
			// The error names the file the links lead to, and a system may keep its
			// temporary folder behind a link of its own.
			real, err := filepath.EvalSymlinks(linked)
			if err != nil {
				t.Fatal(err)
			}
			wal := tc.database + "-wal"
			copyFile(t, filepath.Join(root, wal), filepath.Join(real, wal))
			if tc.alone {
				if err := os.Remove(filepath.Join(root, wal)); err != nil {
					t.Fatal(err)
				}
			}
			before, beside := onDisk(t, real), onDisk(t, root)
			r, err := openOld(context.Background(), root)
			if err == nil {
				r.close()
				t.Fatal("opened")
			}
			if !errors.Is(err, errOldShape) || !strings.Contains(err.Error(), filepath.Join(real, wal)) {
				t.Errorf("err = %v, want %v that names %s", err, errOldShape, filepath.Join(real, wal))
			}
			if !maps.Equal(before, onDisk(t, real)) || !maps.Equal(beside, onDisk(t, root)) {
				t.Error("a refusal changed a folder")
			}
		})
	}
}

// A link to a file that is not there, as on a disk that is not mounted, is no
// missing file: what it led to may hold rows.
func TestALinkThatLeadsNowhereIsAnError(t *testing.T) {
	for _, tc := range []struct {
		name string
		// beside puts the link beside the real file.
		beside bool
	}{
		{"relevo-local.db", false}, {"relevo.db-wal", false}, {"relevo-local.db-wal", false}, {"relevo.db-wal", true},
	} {
		real, root := linkedOld(t)
		path := filepath.Join(root, tc.name)
		if tc.beside {
			path = filepath.Join(real, tc.name)
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		link(t, filepath.Join(real, "gone"), path)
		r, err := openOld(context.Background(), root)
		if err == nil {
			r.close()
		}
		if !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), tc.name) {
			t.Errorf("%s: err = %v, want one that names it", path, err)
		}
	}

	root := t.TempDir()
	oldfixture.Build(t, root, oldfixture.Spec{NoLocalFile: true})
	r := mustOpen(t, root)
	link(t, filepath.Join(root, "gone"), filepath.Join(root, "relevo-local.db"))
	if err := r.unchanged(); !errors.Is(err, errOldChanged) {
		t.Errorf("a local link that appeared: %v, want %v", err, errOldChanged)
	}
}

// One -wal found by two names is no second one, and an empty one holds nothing.
func TestOpenReadsOneWALWithTwoNames(t *testing.T) {
	for name, arrange := range map[string]func(t *testing.T, real, root string) string{
		"the folder is a link": func(t *testing.T, real, root string) string {
			for _, wal := range []string{"relevo.db-wal", "relevo-local.db-wal"} {
				if err := os.Rename(filepath.Join(root, wal), filepath.Join(real, wal)); err != nil {
					t.Fatal(err)
				}
			}
			folder := filepath.Join(t.TempDir(), "relevo")
			link(t, real, folder)
			return folder
		},
		"the wal is a link": func(t *testing.T, real, root string) string {
			if err := os.Rename(filepath.Join(root, "relevo.db-wal"), filepath.Join(real, "relevo.db-wal")); err != nil {
				t.Fatal(err)
			}
			// Relative, so it leads nowhere from any other folder.
			to, err := filepath.Rel(root, filepath.Join(real, "relevo.db-wal"))
			if err != nil {
				t.Fatal(err)
			}
			link(t, to, filepath.Join(root, "relevo.db-wal"))
			return root
		},
		"an empty one at the real file": func(t *testing.T, real, root string) string {
			overwrite("relevo.db-wal", "")(t, real)
			return root
		},
	} {
		t.Run(name, func(t *testing.T) {
			real, root := linkedOld(t)
			r := mustOpen(t, arrange(t, real, root))
			if rows, _ := rowsOf(t, r, "binding_record"); len(rows) != 8 {
				t.Errorf("read %d records, want 8", len(rows))
			}
			if err := r.unchanged(); err != nil {
				t.Errorf("unchanged: %v", err)
			}
		})
	}
}

// A release that never ran its daemon left no mark that the settings were split.
// They are read all the same: the build takes this machine's fields out itself.
func TestOpenReadsSettingsThatWereNeverSplit(t *testing.T) {
	policy := []oldfixture.Row{{Table: "config_doc", Values: fields{"name": "policy", "body": "{}"}}}
	for name, spec := range map[string]oldfixture.Spec{
		"in the local file":  {NotSplit: true, Local: policy},
		"in the shared file": {NotSplit: true, Shared: policy},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			oldfixture.Build(t, root, spec)
			if rows, _ := rowsOf(t, mustOpen(t, root), "config_doc"); len(rows) != 1 {
				t.Errorf("read %d sections, want 1", len(rows))
			}
		})
	}
}

// write runs a statement on a database as another program would.
func write(t testing.TB, path, statement string) {
	t.Helper()
	pool, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	if _, err := pool.Exec(statement); err != nil {
		t.Fatal(err)
	}
}

func TestOpenRefuses(t *testing.T) {
	const advice = "install v0.27.3, run any relevo command once, then upgrade"
	for _, tc := range []struct {
		name string
		spec oldfixture.Spec
		// change runs on the built folder.
		change func(t *testing.T, root string)
		want   error
		say    string
	}{
		{name: "an older schema", spec: oldfixture.Spec{Version: 32}, want: errOldVersion, say: advice},
		{name: "a newer schema", spec: oldfixture.Spec{Extra: []string{`INSERT INTO schema_version VALUES (34, '')`}}, want: errNewVersion, say: "34"},
		{name: "no installation file", change: func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, "installation.json")); err != nil {
				t.Fatal(err)
			}
		}, want: errOldVersion, say: "installation.json"},
		{name: "an installation file that is none", change: overwrite("installation.json", "{"), say: "installation.json"},
		{name: "no database", change: func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, "relevo.db")); err != nil {
				t.Fatal(err)
			}
		}, want: fs.ErrNotExist, say: "relevo.db"},
		{name: "a file that is no database", change: overwrite("relevo-local.db", strings.Repeat("not a database ", 99)), say: "relevo-local.db"},
		{name: "a file with no schema yet", change: overwrite("relevo-local.db", ""), want: errOldVersion, say: advice},
		{name: "an unfinished rollback", change: overwrite("relevo.db-journal", "x"), want: errOldShape, say: "relevo.db-journal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			oldfixture.Build(t, root, tc.spec)
			if tc.change != nil {
				tc.change(t, root)
			}
			before := onDisk(t, root)
			r, err := openOld(context.Background(), root)
			if err == nil {
				r.close()
				t.Fatal("opened")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
			if !strings.Contains(err.Error(), tc.say) {
				t.Errorf("err = %v, want it to say %q", err, tc.say)
			}
			if after := onDisk(t, root); !maps.Equal(before, after) {
				t.Errorf("a refusal changed the folder:\n%v\nwant\n%v", after, before)
			}
		})
	}
}

func overwrite(name, body string) func(*testing.T, string) {
	return func(t *testing.T, root string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A state folder nothing can be made in cannot be read without a trace, and
// could not be converted either.
func TestOpenNeedsAWritableFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may write anywhere")
	}
	root := t.TempDir()
	oldfixture.Build(t, root, oldfixture.Spec{})
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
	if _, err := openOld(context.Background(), root); !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), root) {
		t.Errorf("err = %v, want a refusal that names %s", err, root)
	}
}

// A folder that stays locked by another process is left to it.
func TestAShadowFolderHasOneReader(t *testing.T) {
	root := t.TempDir()
	s, err := newShadow(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.remove()
	if lock, err := lockShadow(s.dir); err != nil || lock != nil {
		t.Errorf("a second reader got the folder: %v, %v", lock, err)
	}
	if err := os.WriteFile(filepath.Join(root, shadowPrefix+"note"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sweepShadows(root); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{s.dir, filepath.Join(root, shadowPrefix+"note")} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("the sweep took %s: %v", path, err)
		}
	}
}

// Whatever a system says of a folder that is gone, it is swept, and one that is there and
// cannot be locked is not.
func TestAFolderThatIsGoneIsSwept(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		dir  string
		err  error
		want bool
	}{
		{filepath.Join(dir, "removed"), syscall.EINVAL, true},
		{filepath.Join(dir, "removed"), fs.ErrNotExist, true},
		{dir, syscall.EINVAL, false},
		{dir, fs.ErrPermission, false},
	} {
		if got := gone(c.dir, c.err); got != c.want {
			t.Errorf("gone(%s, %v) = %v, want %v", c.dir, c.err, got, c.want)
		}
	}
}

// Processes that open at one time must not take each other's folders for left
// ones, whether just made or just being removed.
func TestManyProcessesMayOpenAtOnce(t *testing.T) {
	root := t.TempDir()
	oldfixture.Build(t, root, oldfixture.Spec{KeepWAL: true})
	before := onDisk(t, root)
	var openers [5]*exec.Cmd
	var said [len(openers)]strings.Builder
	for i := range openers {
		openers[i] = exec.Command(os.Args[0])
		openers[i].Env = append(os.Environ(), openerEnv+"="+root)
		openers[i].Stdout = &said[i]
		if err := openers[i].Start(); err != nil {
			t.Fatal(err)
		}
	}
	for i, opener := range openers {
		if err := opener.Wait(); err != nil {
			t.Errorf("opener %d: %v: %s", i, err, said[i].String())
		}
	}
	if after := onDisk(t, root); !maps.Equal(before, after) {
		t.Errorf("they left\n%v\nwant\n%v", after, before)
	}
}

// Another reader that is making its folder is waited for, and not for ever.
func TestAShadowIsMadeOneAtATime(t *testing.T) {
	root := t.TempDir()
	release, err := lockRoot(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := newShadow(ctx, root); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), root) {
		t.Errorf("err = %v, want it to give up on %s", err, root)
	}
	if left := onDisk(t, root); len(left) != 0 {
		t.Errorf("giving up left %v", left)
	}

	go func() {
		time.Sleep(50 * time.Millisecond)
		release()
	}()
	s, err := newShadow(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	s.remove()
}

// A folder its owner removes between being listed and being looked at is swept.
func TestAFolderThatWentIsSwept(t *testing.T) {
	if err := sweepShadow(filepath.Join(t.TempDir(), shadowPrefix+"gone")); err != nil {
		t.Error(err)
	}
}

// Nothing is opened when the second names cannot be made as they must be.
func TestAShadowThatCannotBeMadeIsAnError(t *testing.T) {
	root := t.TempDir()
	if _, err := newShadow(context.Background(), filepath.Join(root, "none")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("in a folder that is not there: %v", err)
	}
	s, err := newShadow(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.remove()
	if _, err := s.link(filepath.Join(root, "none"), "relevo.db"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("of a file that is not there: %v", err)
	}
	for _, name := range []string{"db", "db-wal"} {
		overwrite(name, "x")(t, root)
	}
	overwrite("relevo.db-wal", "x")(t, s.dir)
	if _, err := s.link(filepath.Join(root, "db"), "relevo.db"); !errors.Is(err, fs.ErrExist) {
		t.Errorf("a -wal whose second name is taken: %v", err)
	}
	overwrite("alone", "x")(t, root)
	if _, err := s.link(filepath.Join(root, "alone"), "relevo.db"); !errors.Is(err, fs.ErrExist) {
		t.Errorf("a database whose second name is taken: %v", err)
	}
	overwrite("loop", "x")(t, root)
	link(t, "loop-wal", filepath.Join(root, "loop-wal"))
	if _, err := s.link(filepath.Join(root, "loop"), "loop.db"); err == nil || !strings.Contains(err.Error(), "links") {
		t.Errorf("a -wal that leads to itself: %v", err)
	}

	stuck := filepath.Join(root, shadowPrefix+"stuck")
	if err := os.MkdirAll(filepath.Join(stuck, shadowLock), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := newShadow(context.Background(), root); err == nil || !strings.Contains(err.Error(), stuck) {
		t.Errorf("a left folder that cannot be locked: %v, want it named", err)
	}
}

func TestUnchangedNoticesAnOldVersionAtWork(t *testing.T) {
	for _, tc := range []struct {
		name   string
		spec   oldfixture.Spec
		change func(t *testing.T, root string)
	}{
		{"a write", oldfixture.Spec{}, func(t *testing.T, root string) {
			write(t, filepath.Join(root, "relevo-local.db"), `INSERT INTO kv VALUES ('ui', '{}', '')`)
		}},
		// Most changes to a page leave the file's size as it was.
		{"a write in place", oldfixture.Spec{}, func(t *testing.T, root string) {
			f, err := os.OpenFile(filepath.Join(root, "relevo.db"), os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			if _, err := f.WriteAt([]byte("xx"), 100); err != nil {
				t.Fatal(err)
			}
		}},
		{"a wal that grew", oldfixture.Spec{KeepWAL: true}, func(t *testing.T, root string) {
			appendTo(t, filepath.Join(root, "relevo.db-wal"), "more")
		}},
		// The time stays as it was when both writes fall into one tick of the
		// file system's clock. Only the size then tells.
		{"a wal that grew within one tick", oldfixture.Spec{KeepWAL: true}, func(t *testing.T, root string) {
			path := filepath.Join(root, "relevo.db-wal")
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			appendTo(t, path, "more")
			if err := os.Chtimes(path, fi.ModTime(), fi.ModTime()); err != nil {
				t.Fatal(err)
			}
		}},
		{"a wal that appeared", oldfixture.Spec{}, overwrite("relevo.db-wal", "x")},
		{"a file of the same size put in its place", oldfixture.Spec{}, func(t *testing.T, root string) {
			path := filepath.Join(root, "relevo.db")
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path, path+".was"); err != nil {
				t.Fatal(err)
			}
			overwrite("relevo.db", strings.Repeat("x", int(fi.Size())))(t, root)
			if err := os.Chtimes(path, fi.ModTime(), fi.ModTime()); err != nil {
				t.Fatal(err)
			}
		}},
		{"a file that went", oldfixture.Spec{}, func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, "relevo.db")); err != nil {
				t.Fatal(err)
			}
		}},
		{"a local file that appeared", oldfixture.Spec{NoLocalFile: true}, overwrite("relevo-local.db", "x")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			oldfixture.Build(t, root, tc.spec)
			// A change in the same tick of the file system's clock as the build
			// would leave the time as it was.
			long := time.Now().Add(-time.Hour)
			for name := range onDisk(t, root) {
				if err := os.Chtimes(filepath.Join(root, name), long, long); err != nil {
					t.Fatal(err)
				}
			}
			r := mustOpen(t, root)
			if err := r.unchanged(); err != nil {
				t.Fatalf("before the change: %v", err)
			}
			tc.change(t, root)
			if err := r.unchanged(); !errors.Is(err, errOldChanged) {
				t.Errorf("err = %v, want %v", err, errOldChanged)
			}
		})
	}
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	body, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

// ulidOf spells out the id v0.27.3 gives text at a time.
func ulidOf(at time.Time, text string) string {
	const letters = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	sum := sha256.Sum256([]byte(text))
	id := new(big.Int).SetInt64(at.UnixMilli())
	id.Lsh(id, 80).Add(id, new(big.Int).SetBytes(sum[:10]))
	out := make([]byte, 26)
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = letters[new(big.Int).And(id, big.NewInt(31)).Int64()]
		id.Rsh(id, 5)
	}
	return string(out)
}

// A name a binding can have would be taken for one: its folder is removed with it.
func TestTheReadingFolderIsNoBindingsName(t *testing.T) {
	root := t.TempDir()
	oldfixture.Build(t, root, oldfixture.Spec{})
	r := mustOpen(t, root)
	if name := filepath.Base(r.shadow.dir); store.ValidName(name) == nil {
		t.Errorf("a binding may be called %q", name)
	}
}
