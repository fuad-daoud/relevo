package filestore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "files"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func hashOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// text gets smaller when compressed, noise does not.
func text(n int, seed string) []byte {
	line := []byte("a line of a runner's log, " + seed + "\n")
	return bytes.Repeat(line, n/len(line)+1)[:n]
}

func noise(n int, seed uint64) []byte {
	b := make([]byte, n)
	r := rand.New(rand.NewPCG(seed, 1))
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// given hands out contents one by one, as PutAll's next.
func given(contents ...[]byte) func() (io.Reader, bool, error) {
	return func() (io.Reader, bool, error) {
		if len(contents) == 0 {
			return nil, false, nil
		}
		b := contents[0]
		contents = contents[1:]
		return bytes.NewReader(b), true, nil
	}
}

func put(t *testing.T, s *Store, b []byte) string {
	t.Helper()
	hash, size, err := s.Put(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if hash != hashOf(b) || size != int64(len(b)) {
		t.Fatalf("Put = %s, %d; want %s, %d", hash, size, hashOf(b), len(b))
	}
	return hash
}

func get(s *Store, hash string) ([]byte, error) {
	r, err := s.Open(hash)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(r)
	return b, errors.Join(err, r.Close())
}

func wantStored(t *testing.T, s *Store, want []byte) {
	t.Helper()
	got, err := get(s, hashOf(want))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Open returned %d bytes that are not the %d saved", len(got), len(want))
	}
}

func wantNoTemps(t *testing.T, s *Store) {
	t.Helper()
	entries, err := os.ReadDir(s.temp())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("%s is left in the temporary folder", e.Name())
	}
}

func walked(t *testing.T, s *Store) map[string]int64 {
	t.Helper()
	got := map[string]int64{}
	err := s.Walk(func(hash string, stored int64) error {
		if _, twice := got[hash]; twice {
			t.Errorf("Walk named %s twice", hash)
		}
		got[hash] = stored
		return nil
	})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	return got
}

// storedPath is where hash is on disk, in whichever form it was stored.
func storedPath(t *testing.T, s *Store, hash string) string {
	t.Helper()
	for _, ext := range storedExts {
		if _, err := os.Stat(s.path(hash, ext)); err == nil {
			return s.path(hash, ext)
		}
	}
	t.Fatalf("%s is not stored", hash)
	return ""
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), dirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, fileMode); err != nil {
		t.Fatal(err)
	}
}

func TestTheSmallerFormIsStored(t *testing.T) {
	s := newStore(t)
	for _, c := range []struct {
		name     string
		contents []byte
		ext      string
	}{
		{"text", text(200_000, "x"), ".zst"},
		{"noise", noise(200_000, 1), ""},
		{"a few bytes", []byte("ok\n"), ""},
		{"nothing", nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			hash := put(t, s, c.contents)
			want := filepath.Join(s.dir, hash[:2], hash+c.ext)
			if got := storedPath(t, s, hash); got != want {
				t.Errorf("stored at %s, want %s", got, want)
			}
			wantStored(t, s, c.contents)
			if has, err := s.Has(hash); err != nil || !has {
				t.Errorf("Has = %v, %v; want true", has, err)
			}
		})
	}
	wantNoTemps(t, s)
}

func TestZstdToolOpensAStoredFile(t *testing.T) {
	tool, err := exec.LookPath("zstd")
	if err != nil {
		t.Skip("no zstd on PATH")
	}
	s := newStore(t)
	// Longer than the compressor's window, so the file is made of many blocks.
	want := append(text(9<<20, "x"), noise(1<<20, 1)...)
	out, err := exec.Command(tool, "-d", "-c", s.path(put(t, s, want), zstdExt)).Output()
	if err != nil {
		t.Fatalf("zstd: %v", err)
	}
	if !bytes.Equal(out, want) {
		t.Errorf("zstd unpacked %d bytes that are not the %d saved", len(out), len(want))
	}
}

// TestFolderAboveIsKnownWhateverThePathLooksLike matters because that folder is
// flushed too.
func TestFolderAboveIsKnownWhateverThePathLooksLike(t *testing.T) {
	above := t.TempDir()
	s, err := Open(above + "/files/")
	if err != nil {
		t.Fatal(err)
	}
	if got := filepath.Dir(s.dir); got != above {
		t.Errorf("the folder above is %s, want %s", got, above)
	}
}

// TestOpenFlushesEachFolderBeforeItMakesTheNext pins what lets an Open that
// follows a kill know which names may not be on the disk yet.
func TestOpenFlushesEachFolderBeforeItMakesTheNext(t *testing.T) {
	above := t.TempDir()
	levels := []string{"a", "a/stores", "a/stores/files"}
	var made []int // how many levels exist at each flush
	onStep(t, func(name string) {
		if name != "flush folder" {
			t.Errorf("unexpected step %q", name)
		}
		n := 0
		for _, level := range levels {
			if _, err := os.Stat(filepath.Join(above, level)); err == nil {
				n++
			}
		}
		made = append(made, n)
	})
	open := func(want ...int) {
		t.Helper()
		made = nil
		if _, err := Open(filepath.Join(above, levels[2])); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(made, want) {
			t.Errorf("flushed with %v levels made, want %v", made, want)
		}
	}
	open(0, 1, 2)
	open()
	// As a kill leaves it: the last folder is there and its name may not be flushed.
	if err := os.RemoveAll(filepath.Join(above, levels[1])); err != nil {
		t.Fatal(err)
	}
	open(1, 2)
}

// TestOpenReportsAFolderItCannotFlush takes the folders away at each flush. The
// error names the folder that was to be flushed, which is the one that holds the
// name just made.
func TestOpenReportsAFolderItCannotFlush(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("folders are not flushed")
	}
	for flush, want := range map[int]string{2: "x", 3: "x/a"} {
		above := t.TempDir()
		n := 0
		onStep(t, func(string) {
			if n++; n == flush {
				if err := os.RemoveAll(filepath.Join(above, "x")); err != nil {
					t.Error(err)
				}
			}
		})
		if err := os.Mkdir(filepath.Join(above, "x"), dirMode); err != nil {
			t.Fatal(err)
		}
		_, err := Open(filepath.Join(above, "x/a/stores/files"))
		var failed *fs.PathError
		if !errors.As(err, &failed) || failed.Op != "open" || failed.Path != filepath.Join(above, want) {
			t.Errorf("flush %d: Open = %v, want the failure to flush %s", flush, err, want)
		}
	}
}

// TestOpenWhileAnotherMakesTheSameFolders has the other one get ahead between the
// look for missing folders and the making of them.
func TestOpenWhileAnotherMakesTheSameFolders(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a/stores/files")
	onStep(t, func(string) {
		if err := os.MkdirAll(dir, dirMode); err != nil {
			t.Error(err)
		}
	})
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, []byte("x"))
	wantStored(t, s, []byte("x"))
}

// TestOpenInAFolderWhoseParentCannotBeRead is a home folder on a machine that
// hides who else has one.
func TestOpenInAFolderWhoseParentCannotBeRead(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("every folder can be read")
	}
	homes := t.TempDir()
	home := filepath.Join(homes, "me")
	if err := os.Mkdir(home, dirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(homes, 0o100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(homes, dirMode) }) // else it cannot be removed
	s, err := Open(filepath.Join(home, "stores/files"))
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, []byte("x"))
	wantStored(t, s, []byte("x"))
}

func TestStoreIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no permission bits")
	}
	s := newStore(t)
	put(t, s, text(1000, "x"))
	put(t, s, noise(1000, 1))
	p, err := s.Partial(hashOf([]byte("later")), 5)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	files := 0
	err = filepath.WalkDir(s.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o700)
		if !d.IsDir() {
			want = 0o600
			files++
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s has mode %o, want %o", path, info.Mode().Perm(), want)
		}
		return nil
	})
	if err != nil || files != 3 {
		t.Fatalf("saw %d files, %v; want 3", files, err)
	}
}

func TestOnlyAHashReachesThePath(t *testing.T) {
	s := newStore(t)
	// A file outside the store that a joined path would find.
	outside := filepath.Join(filepath.Dir(s.dir), "outside")
	writeFile(t, outside, []byte("private"))
	climb := "ab/" + strings.Repeat("./", 24) + "../../outside"
	good := hashOf([]byte("x"))
	for _, bad := range []string{
		"", "a", climb, strings.Repeat(".", 64), strings.Repeat("/", 64),
		good[:63], good + "0", good + ".zst", strings.ToUpper(good), good[:63] + "g", good[:63] + "\x00", "../" + good[3:],
	} {
		if _, err := s.Open(bad); !errors.Is(err, ErrBadHash) {
			t.Errorf("Open(%q) = %v, want ErrBadHash", bad, err)
		}
		if _, err := s.Has(bad); !errors.Is(err, ErrBadHash) {
			t.Errorf("Has(%q) = %v, want ErrBadHash", bad, err)
		}
		if _, err := s.Partial(bad, 1); !errors.Is(err, ErrBadHash) {
			t.Errorf("Partial(%q) = %v, want ErrBadHash", bad, err)
		}
	}
	wantNoTemps(t, s)
}

func TestMissingFile(t *testing.T) {
	s := newStore(t)
	hash := hashOf([]byte("never saved"))
	if _, err := s.Open(hash); !errors.Is(err, ErrMissing) {
		t.Errorf("Open = %v, want ErrMissing", err)
	}
	if has, err := s.Has(hash); has || err != nil {
		t.Errorf("Has = %v, %v; want false", has, err)
	}
}

func TestDamagedFileIsNeverServed(t *testing.T) {
	flip := func(at func(n int) int) func([]byte) []byte {
		return func(b []byte) []byte { b[at(len(b))] ^= 1; return b }
	}
	damages := map[string]func([]byte) []byte{
		"first byte flipped":  flip(func(int) int { return 0 }),
		"middle byte flipped": flip(func(n int) int { return n / 2 }),
		"last byte flipped":   flip(func(n int) int { return n - 1 }),
		"cut in half":         func(b []byte) []byte { return b[:len(b)/2] },
		"last byte cut":       func(b []byte) []byte { return b[:len(b)-1] },
		"emptied":             func([]byte) []byte { return nil },
		"something added":     func(b []byte) []byte { return append(b, "more"...) },
		"zeros":               func(b []byte) []byte { return make([]byte, len(b)) },
	}
	for form, contents := range map[string][]byte{"plain": noise(50_000, 2), "zst": text(50_000, "x")} {
		for name, damage := range damages {
			t.Run(form+" "+name, func(t *testing.T) {
				s := newStore(t)
				hash := put(t, s, contents)
				path := storedPath(t, s, hash)
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, path, damage(b))

				if r, err := s.Open(hash); !errors.Is(err, ErrDamaged) || r != nil {
					t.Fatalf("Open = %v, %v; want ErrDamaged", r, err)
				}
				put(t, s, contents)
				wantStored(t, s, contents)
				wantNoTemps(t, s)
			})
		}
	}
}

// TestGoodFormIsServedBesideADamagedOne covers two versions of the compressor
// that stored one file in different forms.
func TestGoodFormIsServedBesideADamagedOne(t *testing.T) {
	contents := text(50_000, "x")
	hash := hashOf(contents)
	for _, c := range []struct{ name, damagedExt string }{{"damaged zst", zstdExt}, {"damaged plain", plainExt}} {
		t.Run(c.name, func(t *testing.T) {
			s := newStore(t)
			put(t, s, contents)
			writeFile(t, s.path(hash, plainExt), contents)
			writeFile(t, s.path(hash, c.damagedExt), []byte("damaged"))
			wantStored(t, s, contents)
		})
	}
}

// TestFileAskingForTooMuchMemoryIsRefused stores an otherwise valid empty frame
// whose header asks for a 256 MB window.
func TestFileAskingForTooMuchMemoryIsRefused(t *testing.T) {
	s := newStore(t)
	hash := hashOf(nil)
	frame := func(window byte) []byte {
		return []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, window, 0x01, 0x00, 0x00}
	}
	writeFile(t, s.path(hash, zstdExt), frame(18<<3))
	if _, err := s.Open(hash); !errors.Is(err, ErrDamaged) {
		t.Errorf("Open = %v, want ErrDamaged", err)
	}
	writeFile(t, s.path(hash, zstdExt), frame(10<<3))
	wantStored(t, s, nil)
}

func closedFile(t *testing.T) *os.File {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "closed"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestAnUnreadableFileIsNotCalledMissing(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("every file can be read")
	}
	s := newStore(t)
	hash := put(t, s, []byte("x"))
	if err := os.Chmod(storedPath(t, s, hash), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(hash); !errors.Is(err, fs.ErrPermission) || errors.Is(err, ErrMissing) || errors.Is(err, ErrDamaged) {
		t.Errorf("Open = %v, want only the refusal", err)
	}
	if err := os.Chmod(s.shard(hash), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(s.shard(hash), dirMode) }) // or the folder cannot be removed
	if has, err := s.Has(hash); has || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Has = %v, %v; want the refusal", has, err)
	}
	if err := s.Walk(func(string, int64) error { return nil }); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Walk = %v, want the refusal", err)
	}
}

func TestWalkNamesEachStoredFileOnce(t *testing.T) {
	s := newStore(t)
	small, big := noise(100, 1), text(50_000, "x")
	put(t, s, small)
	packed := put(t, s, big)
	info, err := os.Stat(s.path(packed, zstdExt))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, s.path(packed, plainExt), big)

	// None of these is a stored file.
	other := hashOf([]byte("other"))
	writeFile(t, filepath.Join(s.dir, "ab", "notes.txt"), []byte("x"))
	writeFile(t, filepath.Join(s.dir, "zz", "zz"+other[2:]), []byte("x"))
	writeFile(t, filepath.Join(s.dir, other[:2]+"x", other), []byte("x"))
	writeFile(t, filepath.Join(s.dir, "cd", "ef"+other[2:]), []byte("x"))
	writeFile(t, filepath.Join(s.dir, "ef"), []byte("x"))
	if err := os.MkdirAll(s.path(other, plainExt), dirMode); err != nil {
		t.Fatal(err)
	}
	p, err := s.Partial(other, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	got := walked(t, s)
	want := map[string]int64{hashOf(small): int64(len(small)), packed: info.Size() + int64(len(big))}
	if len(got) != len(want) {
		t.Errorf("Walk named %d files, want %d", len(got), len(want))
	}
	for hash, size := range want {
		if got[hash] != size {
			t.Errorf("Walk gave %s %d bytes, want %d", hash, got[hash], size)
		}
	}
}

// TestWalkLeavesOutAFileThatGoesAway removes the second file of a subfolder while
// the first is looked at.
func TestWalkLeavesOutAFileThatGoesAway(t *testing.T) {
	s := newStore(t)
	byShard := map[string]string{}
	var first, second string
	for i := 0; second == ""; i++ {
		hash := hashOf([]byte{byte(i), byte(i >> 8)})
		if other := byShard[hash[:2]]; other != "" {
			first, second = min(hash, other), max(hash, other)
			put(t, s, []byte{byte(i), byte(i >> 8)})
			writeFile(t, s.path(other, plainExt), nil)
		}
		byShard[hash[:2]] = hash
	}
	var got []string
	err := s.Walk(func(hash string, _ int64) error {
		got = append(got, hash)
		return os.Remove(s.path(second, plainExt))
	})
	if err != nil || !slices.Equal(got, []string{first}) {
		t.Errorf("Walk named %v, %v; want only %s", got, err, first)
	}
}

func TestWalkStopsAtTheFirstError(t *testing.T) {
	s := newStore(t)
	put(t, s, []byte("one"))
	put(t, s, []byte("two"))
	stop := errors.New("stop")
	calls := 0
	err := s.Walk(func(string, int64) error { calls++; return stop })
	if !errors.Is(err, stop) || calls != 1 {
		t.Errorf("Walk = %v after %d calls, want the error after 1", err, calls)
	}
}

func TestAStoreThatCannotBeReadIsAnError(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "file")
	writeFile(t, blocked, nil)
	if _, err := Open(blocked); err == nil {
		t.Error("Open made a store out of a file")
	}

	s := newStore(t)
	hash := hashOf([]byte("x"))
	writeFile(t, s.shard(hash), nil) // a file where the subfolder belongs
	if has, err := s.Has(hash); has || err == nil {
		t.Errorf("Has = %v, %v; want an error", has, err)
	}
	if _, _, err := s.Put(strings.NewReader("x")); err == nil {
		t.Error("Put answered for a file it could not store")
	}
	wantNoTemps(t, s)
	if _, err := checked(closedFile(t), plainExt, hash); !errors.Is(err, os.ErrClosed) {
		t.Errorf("checked = %v, want the failed read", err)
	}

	if err := os.RemoveAll(s.dir); err != nil {
		t.Fatal(err)
	}
	if err := s.Walk(func(string, int64) error { return nil }); err == nil {
		t.Error("Walk answered for a store that is gone")
	}
	if _, _, err := s.Put(strings.NewReader("x")); err == nil {
		t.Error("Put answered for a store that is gone")
	}
	if _, err := s.Partial(hash, 1); err == nil {
		t.Error("Partial answered for a store that is gone")
	}
}

func TestOpenClearsOnlyWhatWasAbandoned(t *testing.T) {
	s := newStore(t)
	kept := put(t, s, []byte("stored"))
	const day = 24 * time.Hour
	old := time.Now().Add(-8 * day)
	if err := os.Chtimes(storedPath(t, s, kept), old, old); err != nil {
		t.Fatal(err)
	}
	for name, age := range map[string]time.Duration{
		"put-old": day + time.Hour, "put-young": day - time.Hour,
		"old.part": 7*day + time.Hour, "young.part": 7*day - time.Hour,
	} {
		path := filepath.Join(s.temp(), name)
		writeFile(t, path, []byte("x"))
		when := time.Now().Add(-age)
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Open(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(s.temp())
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if want := []string{"put-young", "young.part"}; !slices.Equal(left, want) {
		t.Errorf("left %v, want %v", left, want)
	}
	wantStored(t, s, []byte("stored"))
}

func TestSweepReportsWhatItCannotClear(t *testing.T) {
	s := newStore(t)
	stuck := filepath.Join(s.temp(), "put-stuck", "inside")
	writeFile(t, stuck, nil)
	old := time.Now().Add(-2 * tempAge)
	if err := os.Chtimes(filepath.Dir(stuck), old, old); err != nil {
		t.Fatal(err)
	}
	if err := s.Sweep(); err == nil {
		t.Error("Sweep said nothing of a leftover it cannot remove")
	}
	if _, err := Open(s.dir); err != nil {
		t.Errorf("Open = %v over a leftover", err)
	}
	if err := At(filepath.Join(t.TempDir(), "none")).Sweep(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Sweep = %v, want the missing folder", err)
	}
}

// TestAReaderMakesNothing opens a store that nothing was saved to yet, as a reader
// of a state folder it may not write to does.
func TestAReaderMakesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "files")
	if _, err := get(At(dir), hashOf(nil)); !errors.Is(err, ErrMissing) {
		t.Errorf("Open = %v, want ErrMissing", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a reader made the folder: %v", err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, []byte("x"))
	wantStored(t, At(dir), []byte("x"))
}

// TestOpenAtReadsFromAnOffset reads both stored forms from each part on, with the whole size.
func TestOpenAtReadsFromAnOffset(t *testing.T) {
	s := newStore(t)
	for form, b := range map[string][]byte{"packed": text(5000, "a"), "plain": noise(5000, 2)} {
		hash := put(t, s, b)
		for _, offset := range []int{0, 1, 4999, 5000, 6000} {
			r, size, err := s.OpenAt(hash, int64(offset))
			if err != nil {
				t.Fatalf("%s from %d: %v", form, offset, err)
			}
			got, err := io.ReadAll(r)
			if err = errors.Join(err, r.Close()); err != nil || size != 5000 || !bytes.Equal(got, b[min(offset, len(b)):]) {
				t.Errorf("%s from %d: %d bytes of %d, %v", form, offset, len(got), size, err)
			}
		}
	}
	if _, _, err := s.OpenAt(hashOf([]byte("x")), 0); !errors.Is(err, ErrMissing) {
		t.Errorf("a file that is not there = %v", err)
	}
}
