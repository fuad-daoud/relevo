package filestore

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// The store a re-executed test binary works on, and the step it dies at.
const (
	childDirEnv  = "RELEVO_FILESTORE_CHILD_DIR"
	childStepEnv = "RELEVO_FILESTORE_CHILD_STEP"
)

// again runs the calling test in another process.
func again(t *testing.T, dir string, env ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(append(os.Environ(), childDirEnv+"="+dir), env...)
	return cmd
}

func onStep(t *testing.T, fn func(name string)) {
	t.Helper()
	before := Step
	t.Cleanup(func() { Step = before })
	Step = fn
}

// batchToKill holds every kind of file, one of them twice.
func batchToKill() [][]byte {
	return [][]byte{text(200_000, "x"), noise(200_000, 1), []byte("ok\n"), nil, []byte("ok\n")}
}

// halfway is one step between its two halves.
type halfway struct {
	halves [2][]byte
	turn   int
}

func (h *halfway) Read(p []byte) (int, error) {
	for h.turn < 2 && len(h.halves[h.turn]) == 0 {
		if h.turn == 0 {
			Step("half written")
		}
		h.turn++
	}
	if h.turn == 2 {
		return 0, io.EOF
	}
	n := copy(p, h.halves[h.turn])
	h.halves[h.turn] = h.halves[h.turn][n:]
	return n, nil
}

func dieAtStep(t *testing.T, dir string) {
	last, err := strconv.Atoi(os.Getenv(childStepEnv))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	onStep(t, func(name string) {
		// Never unlocked by the last one, so no other goroutine gets any further.
		mu.Lock()
		if last--; last > 0 {
			mu.Unlock()
			return
		}
		fmt.Printf("died at: %s\n", name)
		me, err := os.FindProcess(os.Getpid())
		if err == nil {
			err = me.Kill()
		}
		if err != nil {
			panic(err)
		}
		select {}
	})
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	batch := batchToKill()
	_, err = s.PutAll(func() (io.Reader, bool, error) {
		if len(batch) == 0 {
			return nil, false, nil
		}
		b := batch[0]
		batch = batch[1:]
		return &halfway{halves: [2][]byte{b[:len(b)/2], b[len(b)/2:]}}, true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPutIsWholeOrAbsentWhenKilled(t *testing.T) {
	if dir := os.Getenv(childDirEnv); dir != "" {
		dieAtStep(t, dir)
		return
	}
	damaged := noise(200_000, 1)
	diedAt := map[string]bool{}
	for n := 1; ; n++ {
		s := newStore(t)
		// One of the files is there already, damaged at its right size.
		writeFile(t, s.path(hashOf(damaged), plainExt), make([]byte, len(damaged)))
		out, err := again(t, s.dir, childStepEnv+"="+strconv.Itoa(n)).CombinedOutput()
		_, after, died := strings.Cut(string(out), "died at: ")
		if !died {
			if err != nil {
				t.Fatalf("step %d: %v\n%s", n, err, out)
			}
			break
		}
		name, _, _ := strings.Cut(after, "\n")
		diedAt[name] = true

		for _, want := range batchToKill() {
			got, err := get(s, hashOf(want))
			absent := errors.Is(err, ErrMissing) || (errors.Is(err, ErrDamaged) && bytes.Equal(want, damaged))
			if err == nil && !bytes.Equal(got, want) {
				t.Errorf("killed at step %d (%s): another file is served", n, name)
			} else if err != nil && !absent {
				t.Errorf("killed at step %d (%s): %v", n, name, err)
			}
		}
		if _, err := s.PutAll(given(batchToKill()...)); err != nil {
			t.Errorf("killed at step %d (%s): saving again: %v", n, name, err)
		}
		for _, want := range batchToKill() {
			wantStored(t, s, want)
		}
	}
	for _, name := range []string{"write", "half written", "flush file", "rename", "flush folder"} {
		if !diedAt[name] {
			t.Errorf("no process died at %q", name)
		}
	}
}

// TestNamesComeAfterContents pins the order that a kill cannot: what a power cut
// keeps depends on which flush came before which rename.
func TestNamesComeAfterContents(t *testing.T) {
	s := newStore(t)
	var mu sync.Mutex
	var steps []string
	onStep(t, func(name string) {
		mu.Lock()
		defer mu.Unlock()
		steps = append(steps, name)
	})
	runs := func() string {
		var out []string
		for _, name := range steps {
			if len(out) == 0 || !strings.HasPrefix(out[len(out)-1], name) {
				out = append(out, name)
			}
		}
		return strings.Join(out, ", ")
	}
	count := func(name string) (n int) {
		for _, s := range steps {
			if s == name {
				n++
			}
		}
		return n
	}

	a, b := text(1000, "a"), text(1000, "b")
	if _, err := s.PutAll(given(a, b)); err != nil {
		t.Fatal(err)
	}
	if got, want := runs(), "write, flush file, rename, flush folder"; got != want {
		t.Errorf("steps: %s; want %s", got, want)
	}
	// The two subfolders, the store and the folder above it.
	if count("flush file") != 2 || count("rename") != 2 || count("flush folder") != 4 {
		t.Errorf("steps: %v", steps)
	}

	steps = nil
	p := partial(t, s, hashOf([]byte("c")), 1)
	write(t, p, []byte("c"))
	if err := p.Finish(); err != nil {
		t.Fatal(err)
	}
	if got, want := runs(), "write, flush file, rename, flush folder"; got != want || count("flush folder") != 3 {
		t.Errorf("steps of an arrival: %v; want %s, with 3 folders", steps, want)
	}

	steps = nil
	if _, err := s.PutAll(given(a, b)); err != nil {
		t.Fatal(err)
	}
	if got, want := runs(), "write, flush folder"; got != want || count("flush folder") != 4 {
		t.Errorf("steps for stored files: %v; want %s, with all 4 folders", steps, want)
	}
}

func TestProcessesSavingTheSameFilesAtOnce(t *testing.T) {
	var batch [][]byte
	for i := range 40 {
		batch = append(batch, text(20_000, strconv.Itoa(i)), noise(5_000, uint64(i)))
	}
	if dir := os.Getenv(childDirEnv); dir != "" {
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.PutAll(given(batch...)); err != nil {
			t.Fatal(err)
		}
		for _, want := range batch {
			wantStored(t, s, want)
		}
		return
	}
	s := newStore(t)
	// One is damaged, so that they also replace a file at once.
	writeFile(t, s.path(hashOf(batch[0]), zstdExt), []byte("damaged"))
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, err := again(t, s.dir).CombinedOutput(); err != nil {
				t.Errorf("%v\n%s", err, out)
			}
		}()
	}
	wg.Wait()
	if n := len(walked(t, s)); n != len(batch) {
		t.Errorf("%d files stored, want %d", n, len(batch))
	}
	for _, want := range batch {
		wantStored(t, s, want)
	}
	wantNoTemps(t, s)
}

func TestPutAllKeepsTheOrderOfALongBatch(t *testing.T) {
	s := newStore(t)
	var batch [][]byte
	for i := range 2*openAtOnce + 10 {
		batch = append(batch, text(i%500, strconv.Itoa(i)))
	}
	saved, err := s.PutAll(given(batch...))
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != len(batch) {
		t.Fatalf("%d saved, want %d", len(saved), len(batch))
	}
	for i, b := range batch {
		if want := (Saved{Hash: hashOf(b), Size: int64(len(b))}); saved[i] != want {
			t.Fatalf("file %d is %v, want %v", i, saved[i], want)
		}
		wantStored(t, s, b)
	}
	wantNoTemps(t, s)

	if saved, err := s.PutAll(given()); err != nil || len(saved) != 0 {
		t.Errorf("PutAll of nothing = %v, %v", saved, err)
	}
}

type closing struct {
	io.Reader
	closed *int
}

func (c closing) Close() error { *c.closed++; return nil }

func TestPutAllClosesWhatItRead(t *testing.T) {
	s := newStore(t)
	closed := make([]int, 3)
	i := -1
	_, err := s.PutAll(func() (io.Reader, bool, error) {
		i++
		if i == len(closed) {
			return nil, false, nil
		}
		return closing{strings.NewReader(strconv.Itoa(i)), &closed[i]}, true, nil
	})
	if err != nil || !slices.Equal(closed, []int{1, 1, 1}) {
		t.Errorf("readers closed %v times, %v; want once each", closed, err)
	}

	mine := 0
	if _, _, err := s.Put(closing{strings.NewReader("x"), &mine}); err != nil || mine != 0 {
		t.Errorf("Put closed its caller's reader %d times, %v", mine, err)
	}
}

type failing struct{ err error }

func (f failing) Read([]byte) (int, error) { return 0, f.err }

func TestAFailedSaveNamesNothing(t *testing.T) {
	broken := errors.New("broken")
	first := noise(1000, 1)
	for name, second := range map[string]func() (io.Reader, bool, error){
		"a reader fails": func() (io.Reader, bool, error) {
			return io.MultiReader(strings.NewReader("half"), failing{broken}), true, nil
		},
		"next fails": func() (io.Reader, bool, error) { return nil, false, broken },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			calls := 0
			saved, err := s.PutAll(func() (io.Reader, bool, error) {
				calls++
				switch calls {
				case 1:
					return bytes.NewReader(first), true, nil
				case 2:
					return second()
				}
				return nil, false, nil
			})
			if !errors.Is(err, broken) || saved != nil {
				t.Errorf("PutAll = %v, %v; want only the error", saved, err)
			}
			if got := walked(t, s); len(got) != 0 {
				t.Errorf("%d files stored, want none", len(got))
			}
			wantNoTemps(t, s)
		})
	}
	if hash, size, err := newStore(t).Put(failing{broken}); !errors.Is(err, broken) || hash != "" || size != 0 {
		t.Errorf("Put = %q, %d, %v; want only the error", hash, size, err)
	}
}

func TestAFileThatCannotBePackedIsNotSaved(t *testing.T) {
	plain, err := os.Create(filepath.Join(t.TempDir(), "plain"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = plain.Close() }()
	path := filepath.Join(t.TempDir(), "packed")
	writeFile(t, path, nil)
	readOnly, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readOnly.Close() }()
	// Small enough to be held back until the compressor is closed.
	if _, _, err := fill(plain, readOnly, strings.NewReader("x")); err == nil {
		t.Error("fill answered for a file it could not write")
	}
}

// TestAFailureAfterTheWriteIsReported takes the store away from under a save.
func TestAFailureAfterTheWriteIsReported(t *testing.T) {
	for _, c := range []struct{ at, gone string }{
		{"flush file", "."}, {"rename", tempDir}, {"flush folder", "."},
	} {
		t.Run(c.at, func(t *testing.T) {
			s := newStore(t)
			onStep(t, func(name string) {
				if name == c.at {
					_ = os.RemoveAll(filepath.Join(s.dir, c.gone))
				}
			})
			if hash, _, err := s.Put(strings.NewReader("x")); err == nil {
				t.Errorf("Put = %s, want the failure", hash)
			}
		})
	}
	s := newStore(t)
	// A pipe cannot be flushed, and closes without an error.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	f := &staged{Saved: Saved{Hash: hashOf(nil)}, file: w}
	var failed *fs.PathError
	if err := s.place([]*staged{f}); !errors.As(err, &failed) || failed.Op != "sync" {
		t.Errorf("place = %v, want the failed flush", err)
	}
	if has, err := s.Has(f.Hash); has || err != nil {
		t.Errorf("Has = %v, %v after a failed flush; want false", has, err)
	}
}
