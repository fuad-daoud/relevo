//go:build unix

package filestore

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// TestCollectNeverRemovesAFileBeingSaved runs a Collect while two savers are
// between their first Put and the commit that names it. One of them saves a file
// that was stored already and that nothing named.
func TestCollectNeverRemovesAFileBeingSaved(t *testing.T) {
	s := newStore(t)
	unused := put(t, s, []byte("nobody names this"))
	again := put(t, s, text(5000, "stored before and not named yet"))

	var mu sync.Mutex
	named := map[string]bool{}
	save := func(contents []byte) (commit func()) {
		release, err := s.Hold()
		if err != nil {
			t.Fatal(err)
		}
		hash := put(t, s, contents)
		return func() {
			mu.Lock()
			named[hash] = true
			mu.Unlock()
			release()
		}
	}
	first := save(text(5000, "stored before and not named yet"))
	second := save(noise(5000, 1))

	type result struct {
		removed int
		err     error
	}
	done := make(chan result, 1)
	go func() {
		other, err := Open(s.dir) // as another process would
		if err != nil {
			done <- result{err: err}
			return
		}
		n, err := other.Collect(func(hash string) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			return named[hash], nil
		})
		done <- result{n, err}
	}()
	for _, commit := range []func(){first, second} {
		select {
		case r := <-done:
			t.Fatalf("Collect ended with %+v while a file was being saved", r)
		case <-time.After(100 * time.Millisecond):
		}
		commit()
	}
	if r := <-done; r.err != nil || r.removed != 1 {
		t.Errorf("Collect = %+v, want 1 removed", r)
	}
	wantStored(t, s, noise(5000, 1))
	if has, err := s.Has(again); !has || err != nil {
		t.Errorf("Has = %v, %v for the file saved twice, want it kept", has, err)
	}
	if has, err := s.Has(unused); has || err != nil {
		t.Errorf("Has = %v, %v for the unused file, want it gone", has, err)
	}
}

func TestCollectRemovesBothFormsAndSweeps(t *testing.T) {
	s := newStore(t)
	both := text(5000, "x")
	hash := put(t, s, both)
	writeFile(t, s.path(hash, plainExt), both)
	kept := put(t, s, []byte("kept"))
	left := filepath.Join(s.temp(), "put-old")
	writeFile(t, left, nil)
	old := time.Now().Add(-2 * tempAge)
	if err := os.Chtimes(left, old, old); err != nil {
		t.Fatal(err)
	}

	removed, err := s.Collect(func(hash string) (bool, error) { return hash == kept, nil })
	if err != nil || removed != 1 {
		t.Errorf("Collect = %d, %v; want 1", removed, err)
	}
	if got := walked(t, s); len(got) != 1 || got[kept] == 0 {
		t.Errorf("Walk names %v, want only %s", got, kept)
	}
	wantNoTemps(t, s)
}

// TestCollectStopsWhenItCannotTell keeps every file that used gives no answer for.
func TestCollectStopsWhenItCannotTell(t *testing.T) {
	s := newStore(t)
	hashes := []string{put(t, s, []byte("a")), put(t, s, []byte("b"))}
	slices.Sort(hashes)
	failed := errors.New("no database")
	removed, err := s.Collect(func(hash string) (bool, error) {
		if hash == hashes[0] {
			return false, nil
		}
		return false, failed
	})
	if removed != 1 || !errors.Is(err, failed) {
		t.Errorf("Collect = %d, %v; want 1 and the failure", removed, err)
	}
	if has, err := s.Has(hashes[1]); !has || err != nil {
		t.Errorf("Has = %v, %v for the file used could not answer for", has, err)
	}

	if err := os.Chmod(s.shard(hashes[1]), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(s.shard(hashes[1]), dirMode) })
	if os.Geteuid() != 0 {
		if n, err := s.Collect(func(string) (bool, error) { return false, nil }); n != 0 || !errors.Is(err, fs.ErrPermission) {
			t.Errorf("Collect = %d, %v where nothing can be removed", n, err)
		}
	}
}

func TestALockThatCannotBeTakenIsAnError(t *testing.T) {
	s := At(filepath.Join(t.TempDir(), "never made"))
	if release, err := s.Hold(); release != nil || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Hold = %v, want the missing folder", err)
	}
	if _, err := s.Collect(nil); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Collect = %v, want the missing folder", err)
	}
}
