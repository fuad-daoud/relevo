package filestore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const (
	// atOnce is how many files are written or flushed together. A disk answers
	// many flushes in about the time of one.
	atOnce = 8
	// openAtOnce caps the files written and not yet flushed. Each stays open until
	// then, because a write that failed in the background is only sure to be
	// reported to the file that made it, and a process may have few files open.
	openAtOnce = 128
)

// step is called before each action on the disk. A test replaces it to see their
// order, or to die between two of them.
var step = func(string) {}

type Saved struct {
	Hash string
	// Size is that of the contents, not of the file they are stored in.
	Size int64
}

// staged is a file written under a temporary name.
type staged struct {
	Saved
	ext  string
	file *os.File
}

// Put stores what r holds and returns its name. See PutAll.
func (s *Store) Put(r io.Reader) (hash string, size int64, err error) {
	given := false
	saved, err := s.PutAll(func() (io.Reader, bool, error) {
		if given {
			return nil, false, nil
		}
		given = true
		// Without its Close method r stays the caller's to close.
		return struct{ io.Reader }{r}, true, nil
	})
	if err != nil {
		return "", 0, err
	}
	return saved[0].Hash, saved[0].Size, nil
}

// PutAll stores every file next hands out and returns them in that order. next
// answers false after the last one. It is never called twice at once, but it is
// called again before earlier readers are done with, so no two may share state. A
// reader that has a Close method is closed as soon as it is read.
//
// The caller keeps a Hold from before the call to the commit that names the files.
//
// When PutAll returns, the files outlast a power cut, so a row may name them. A
// process that dies earlier leaves whole files that nothing names, and the same is
// true after an error: a file is only given its name once its contents are on the
// disk.
func (s *Store) PutAll(next func() (io.Reader, bool, error)) ([]Saved, error) {
	var all []Saved
	for more := true; more; {
		batch, left, err := s.stage(next)
		if err == nil {
			err = s.place(batch)
		}
		if err != nil {
			for _, f := range batch {
				f.discard()
			}
			return nil, fmt.Errorf("filestore: save: %w", err)
		}
		for _, f := range batch {
			all = append(all, f.Saved)
		}
		more = left
	}
	if err := s.flushFolders(all); err != nil {
		return nil, fmt.Errorf("filestore: save: %w", err)
	}
	return all, nil
}

// stage writes the next files under temporary names. more is false once next has
// no others. On an error the caller discards what batch holds.
func (s *Store) stage(next func() (io.Reader, bool, error)) (batch []*staged, more bool, err error) {
	var mu sync.Mutex
	more = true
	err = together(func() (bool, error) {
		mu.Lock()
		if !more || len(batch) == openAtOnce {
			mu.Unlock()
			return false, nil
		}
		r, ok, err := next()
		if err != nil || !ok {
			more = false
			mu.Unlock()
			return false, err
		}
		f := &staged{}
		batch = append(batch, f)
		mu.Unlock()
		if c, ok := r.(io.Closer); ok {
			defer func() { _ = c.Close() }() // it was only read, and that is done
		}
		return true, s.write(f, r)
	})
	return batch, more, err
}

// write fills f with the contents of r in whichever form is smaller. Both forms
// are written, because only the end of r tells which one that is. The other one is
// removed before it is ever flushed, so it costs no wait for the disk.
func (s *Store) write(f *staged, r io.Reader) error {
	if p, ok := r.(*packedContents); ok {
		return s.writeFrame(f, p.frame)
	}
	step("write")
	var (
		packed     *os.File
		saved      Saved
		packedSize int64
	)
	plain, err := os.CreateTemp(s.temp(), "put-*")
	if err == nil {
		packed, err = os.CreateTemp(s.temp(), "put-*")
	}
	if err == nil {
		saved, packedSize, err = fill(plain, packed, r)
	}
	if err != nil {
		drop(plain)
		drop(packed)
		return err
	}
	if packedSize < saved.Size {
		drop(plain)
		*f = staged{Saved: saved, ext: zstdExt, file: packed}
		return nil
	}
	drop(packed)
	*f = staged{Saved: saved, ext: plainExt, file: plain}
	return nil
}

// packers are shared because each holds several megabytes of tables. A pool lets
// the garbage collector free them between saves.
var packers = sync.Pool{New: func() any {
	// The options are constants zstd accepts, so this cannot fail.
	enc, _ := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(3)),
		zstd.WithEncoderConcurrency(1))
	return enc
}}

// fill copies r into both files and returns what it read and the size of packed.
func fill(plain, packed *os.File, r io.Reader) (Saved, int64, error) {
	enc := packers.Get().(*zstd.Encoder)
	enc.Reset(packed)
	defer func() {
		enc.Reset(nil)
		packers.Put(enc)
	}()
	sum := sha256.New()
	size, err := io.Copy(io.MultiWriter(sum, plain, enc), r)
	if err != nil {
		return Saved{}, 0, err
	}
	if err := enc.Close(); err != nil {
		return Saved{}, 0, err
	}
	packedSize, err := packed.Seek(0, io.SeekCurrent)
	return Saved{Hash: hex.EncodeToString(sum.Sum(nil)), Size: size}, packedSize, err
}

// place gives the files their names. Contents already stored are kept, but only
// after reading them to the end: a damaged file has the right name too, and its
// size can be right as well, so anything less would keep the damage and throw the
// good copy away.
func (s *Store) place(batch []*staged) error {
	err := each(len(batch), func(i int) error {
		f := batch[i]
		if s.good(f.Hash) {
			f.discard()
			return nil
		}
		step("flush file")
		if err := f.file.Sync(); err != nil {
			return err
		}
		return f.file.Close()
	})
	if err != nil {
		return err
	}
	return each(len(batch), func(i int) error {
		f := batch[i]
		if f.file == nil {
			return nil
		}
		if err := os.Mkdir(s.shard(f.Hash), dirMode); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		step("rename")
		if err := os.Rename(f.file.Name(), s.path(f.Hash, f.ext)); err != nil {
			return err
		}
		f.file = nil
		return nil
	})
}

func (s *Store) good(hash string) bool {
	r, err := s.Open(hash)
	if err != nil {
		return false
	}
	_ = r.Close() // it was only read
	return true
}

// flushFolders makes the names of the files outlast a power cut. It covers the
// files that were stored already and the folders that existed already: another
// process may have made them a moment ago and not have got this far itself. The
// folder above the store is flushed for the same reason, as it names the store.
func (s *Store) flushFolders(files []Saved) error {
	if len(files) == 0 {
		return nil
	}
	folders := []string{filepath.Dir(s.dir), s.dir}
	seen := map[string]bool{}
	for _, f := range files {
		if shard := s.shard(f.Hash); !seen[shard] {
			seen[shard] = true
			folders = append(folders, shard)
		}
	}
	return each(len(folders), func(i int) error {
		step("flush folder")
		return syncDir(folders[i])
	})
}

func (f *staged) discard() {
	drop(f.file)
	f.file = nil
}

// drop removes a temporary file. One that cannot be removed is left to sweep, and
// is never a reason to fail a save. It is closed first, as Windows does not remove
// an open file. There is none when it is nil.
func drop(f *os.File) {
	if f == nil {
		return
	}
	_ = f.Close()
	_ = os.Remove(f.Name())
}

// each runs work for 0 to n-1, some at once, until one fails.
func each(n int, work func(i int) error) error {
	var mu sync.Mutex
	next := 0
	return together(func() (bool, error) {
		mu.Lock()
		i := next
		next++
		mu.Unlock()
		if i >= n {
			return false, nil
		}
		return true, work(i)
	})
}

// together calls turn from several goroutines, each until turn answers false or
// any of them fails. It returns the first error, once all have ended.
func together(turn func() (more bool, err error)) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	failed := func(err error) bool {
		mu.Lock()
		defer mu.Unlock()
		if first == nil {
			first = err
		}
		return first != nil
	}
	for range atOnce {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !failed(nil) {
				more, err := turn()
				if failed(err) || !more {
					return
				}
			}
		}()
	}
	wg.Wait()
	return first
}
