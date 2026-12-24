//go:build unix

package filestore

import (
	"bytes"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"
)

const room = 100_000

// TestNothingIsKeptWhenTheDiskFills uses a limit on the size of a file for the
// full disk: the write fails part way through in the same place. The limit holds
// for a whole process, so it is set in another one.
func TestNothingIsKeptWhenTheDiskFills(t *testing.T) {
	dir := os.Getenv(childDirEnv)
	if dir == "" {
		if out, err := again(t, newStore(t).dir).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	signal.Ignore(syscall.SIGXFSZ)
	var was unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_FSIZE, &was); err != nil {
		t.Fatal(err)
	}
	full := was
	full.Cur = room
	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &full); err != nil {
		t.Fatal(err)
	}

	fits, tooBig := []byte("fits"), noise(1<<20, 1)
	if _, err := s.PutAll(given(fits, tooBig)); !errors.Is(err, syscall.EFBIG) {
		t.Errorf("PutAll = %v, want the failed write", err)
	}
	if got := walked(t, s); len(got) != 0 {
		t.Errorf("%d files stored, want none", len(got))
	}
	wantNoTemps(t, s)
	// A frame that is stored as it came.
	if _, err := putPacked(s, frameOf(t, slices.Concat(noise(1<<20, 2), make([]byte, 1<<20)), zstd.SpeedDefault)); !errors.Is(err, syscall.EFBIG) {
		t.Errorf("PutAll of a frame = %v, want the failed write", err)
	}
	if got := walked(t, s); len(got) != 0 {
		t.Errorf("%d files stored, want none", len(got))
	}
	wantNoTemps(t, s)

	p, err := s.Partial(hashOf(tooBig), int64(len(tooBig)))
	if err != nil {
		t.Fatal(err)
	}
	// In pieces that end at the limit, as a system may cut a write short there or
	// refuse it whole.
	for piece := range slices.Chunk(tooBig, room/10) {
		if _, err = p.Write(piece); err != nil {
			break
		}
	}
	if !errors.Is(err, syscall.EFBIG) || p.Offset() != room {
		t.Errorf("Write: %v at offset %d; want the failure at %d", err, p.Offset(), room)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &was); err != nil {
		t.Fatal(err)
	}
	// With room again, the arrival goes on from what did fit.
	p, err = s.Partial(hashOf(tooBig), int64(len(tooBig)))
	if err != nil {
		t.Fatal(err)
	}
	if p.Offset() != room {
		t.Errorf("resumed at %d, want %d", p.Offset(), room)
	}
	if _, err := bytes.NewReader(tooBig[p.Offset():]).WriteTo(p); err != nil {
		t.Fatal(err)
	}
	if err := p.Finish(); err != nil {
		t.Fatal(err)
	}
	wantStored(t, s, tooBig)
}

// TestALongBatchKeepsFewFilesOpen saves more files than a process may have open.
// 256 is what macOS gives a process that does not ask for more.
func TestALongBatchKeepsFewFilesOpen(t *testing.T) {
	const mayOpen = 256
	dir := os.Getenv(childDirEnv)
	if dir == "" {
		if out, err := again(t, newStore(t).dir).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	limit.Cur = mayOpen
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var batch [][]byte
	for i := range 2 * mayOpen {
		batch = append(batch, []byte(strconv.Itoa(i)))
	}
	if _, err := s.PutAll(given(batch...)); err != nil {
		t.Fatal(err)
	}
	for _, want := range batch {
		wantStored(t, s, want)
	}
}

// TestAnArrivalWithNoEndCannotBeResumed puts a pipe where the arrived part
// belongs, as a pipe has no length to resume from.
func TestAnArrivalWithNoEndCannotBeResumed(t *testing.T) {
	s := newStore(t)
	hash := hashOf([]byte("x"))
	if err := unix.Mkfifo(filepath.Join(s.temp(), hash+".part"), fileMode); err != nil {
		t.Fatal(err)
	}
	if p, err := s.Partial(hash, 1); !errors.Is(err, syscall.ESPIPE) {
		t.Errorf("Partial = %v, %v; want the failed seek", p, err)
	}
}
