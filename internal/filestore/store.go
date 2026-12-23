// Package filestore keeps whole files in one folder, each named by the SHA-256
// of its contents. A stored file is never changed, so equal contents are stored
// once, and a damaged file is recognised by its name.
package filestore

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

var (
	ErrMissing = errors.New("filestore: no such file")
	// ErrDamaged reports a stored file whose contents are not the ones its name
	// promises. Saving the right contents again replaces it.
	ErrDamaged = errors.New("filestore: a stored file is damaged")
	// ErrBadHash reports an argument that is not 64 lowercase hex characters.
	// Hashes arrive from other machines and become paths, so nothing else is let
	// near one.
	ErrBadHash = errors.New("filestore: not a file hash")
	// ErrWrongContents reports an arrival that is not the file it was sent as.
	ErrWrongContents = errors.New("filestore: the contents that arrived do not match their hash")
)

const (
	dirMode  = 0o700
	fileMode = 0o600

	hashLen = 64
	// shardLen is how much of the hash names the subfolder, which keeps any one
	// folder small.
	shardLen = 2

	plainExt = ""
	zstdExt  = ".zst"

	// tempDir is inside the store because only a rename within one filesystem is
	// atomic.
	tempDir = "tmp"
	partExt = ".part"
	// partAge is when an arrival that has not grown counts as abandoned. It is worth
	// keeping for as long as another machine may stay away.
	partAge = 7 * 24 * time.Hour
	// tempAge is the same for every other file in tempDir. Nothing can go on with
	// what a dead save left, so it only has to be longer than a save can take.
	tempAge = 24 * time.Hour
)

// storedExts are the two ways a file is stored. Both can exist for one hash:
// two versions of the compressor may disagree on which is smaller, and a damaged
// one may sit beside the good one that replaced it.
var storedExts = []string{zstdExt, plainExt}

// Store is one such folder. Any number of processes may use it at once.
//
// Between a save and the commit of the row that names it, a file in use looks like
// an unused one. So a saver keeps a Hold from its first write to that commit, and
// Collect, the only thing here that removes a stored file, waits for every Hold.
type Store struct {
	dir string
}

// At is the store in dir for a reader: it makes nothing, so a store nobody has
// saved to yet is one in which every file is ErrMissing.
func At(dir string) *Store { return &Store{dir: filepath.Clean(dir)} }

// Open makes the folder when it is missing and sweeps it.
func Open(dir string) (*Store, error) {
	s := At(dir)
	if err := s.makeFolders(); err != nil {
		return nil, fmt.Errorf("filestore: %w", err)
	}
	_ = s.Sweep() // a leftover that stays harms nothing, and the next sweep tries again
	return s, nil
}

// makeFolders makes the store and the folders above it that are missing, so that
// they outlast a power cut. Before it makes a folder it flushes the name of the one
// above. So when a folder exists, the names of all that were made above it are on
// the disk, and after a kill at any point only the last one made may not be: the
// next Open starts with that one. The store's own name is left to flushFolders.
func (s *Store) makeFolders() error {
	var missing []string
	// A Windows drive that does not exist is its own parent, and ends the loop.
	for dir := s.dir; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			break
		}
		missing = append(missing, dir)
	}
	slices.Reverse(missing)
	for i, dir := range missing {
		Step("flush folder")
		err := syncDir(filepath.Dir(filepath.Dir(dir)))
		// The first is the name of a folder that was there already. That can be a home
		// folder inside one that only root may read, and then it needs no flush.
		if err == nil || i == 0 {
			err = os.Mkdir(dir, dirMode)
		}
		// Another process may be making the same folders.
		if err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return os.MkdirAll(s.temp(), dirMode)
}

// Sweep clears what abandoned saves and arrivals left. A process that runs for days
// has to call it now and then, as Open does it only once. One file that cannot be
// removed does not keep the others.
func (s *Store) Sweep() error {
	now := time.Now()
	entries, err := os.ReadDir(s.temp())
	if err != nil {
		return fmt.Errorf("filestore: sweep: %w", err)
	}
	var failed []error
	for _, e := range entries {
		age := tempAge
		if filepath.Ext(e.Name()) == partExt {
			age = partAge
		}
		info, err := e.Info()
		if err == nil && now.Sub(info.ModTime()) > age {
			err = os.Remove(filepath.Join(s.temp(), e.Name()))
		}
		// Another process may be sweeping too, or have just finished its save.
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			failed = append(failed, err)
		}
	}
	if err := errors.Join(failed...); err != nil {
		return fmt.Errorf("filestore: sweep: %w", err)
	}
	return nil
}

func (s *Store) temp() string { return filepath.Join(s.dir, tempDir) }

func (s *Store) shard(hash string) string { return filepath.Join(s.dir, hash[:shardLen]) }

func (s *Store) path(hash, ext string) string { return filepath.Join(s.shard(hash), hash+ext) }

// IsHash is false for what every method here answers with ErrBadHash.
func IsHash(hash string) bool { return len(hash) == hashLen && isLowerHex(hash) }

func checkHash(hash string) error {
	if !IsHash(hash) {
		return fmt.Errorf("%w: %.80q", ErrBadHash, hash)
	}
	return nil
}

func isLowerHex(s string) bool {
	return strings.Trim(s, "0123456789abcdef") == ""
}

// Has reports whether a file is stored under hash. It does not read the file, so
// only Open tells whether it is undamaged.
func (s *Store) Has(hash string) (bool, error) {
	if err := checkHash(hash); err != nil {
		return false, err
	}
	_, found, err := s.stored(hash)
	return found, err
}

// stored is the space hash takes on disk, over both forms.
func (s *Store) stored(hash string) (size int64, found bool, err error) {
	for _, ext := range storedExts {
		info, err := os.Stat(s.path(hash, ext))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, false, fmt.Errorf("filestore: %w", err)
		}
		if info.Mode().IsRegular() {
			size += info.Size()
			found = true
		}
	}
	return size, found, nil
}

// Walk calls fn once for every stored hash, in order, with the bytes it takes on
// disk. A file that goes away meanwhile is left out. An error from fn ends the
// walk and is returned.
func (s *Store) Walk(fn func(hash string, stored int64) error) error {
	shards, err := os.ReadDir(s.dir)
	if err != nil {
		return fmt.Errorf("filestore: %w", err)
	}
	for _, shard := range shards {
		if !shard.IsDir() || len(shard.Name()) != shardLen || !isLowerHex(shard.Name()) {
			continue
		}
		if err := s.walkShard(shard.Name(), fn); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) walkShard(shard string, fn func(hash string, stored int64) error) error {
	entries, err := os.ReadDir(filepath.Join(s.dir, shard))
	if err != nil {
		return fmt.Errorf("filestore: %w", err)
	}
	var hashes []string
	for _, e := range entries {
		hash := strings.TrimSuffix(e.Name(), zstdExt)
		if checkHash(hash) == nil && hash[:shardLen] == shard {
			hashes = append(hashes, hash)
		}
	}
	// The two forms of one hash sort next to each other.
	for _, hash := range slices.Compact(hashes) {
		size, found, err := s.stored(hash)
		if err == nil && found {
			err = fn(hash, size)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Open returns the contents stored under hash. It reads the whole file and
// checks it first, so a caller never sees part of a damaged one: that is
// ErrDamaged, and a hash with no file is ErrMissing.
func (s *Store) Open(hash string) (io.ReadCloser, error) {
	r, _, err := s.OpenAt(hash, 0)
	return r, err
}

// OpenAt is Open from an offset on, with the size of the whole contents, which a sender has to
// name before the first piece. An offset past the end leaves nothing to read.
func (s *Store) OpenAt(hash string, offset int64) (io.ReadCloser, int64, error) {
	c, err := s.open(hash)
	if err != nil {
		return nil, 0, err
	}
	if _, err := io.CopyN(io.Discard, c, offset); err != nil && !errors.Is(err, io.EOF) {
		_ = c.Close() // only read
		return nil, 0, fmt.Errorf("filestore: %w", err)
	}
	return c, c.size, nil
}

func (s *Store) open(hash string) (*contents, error) {
	if err := checkHash(hash); err != nil {
		return nil, err
	}
	failure := fmt.Errorf("%w: %s", ErrMissing, hash)
	for _, ext := range storedExts {
		f, err := os.Open(s.path(hash, ext))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			failure = fmt.Errorf("filestore: %w", err)
			continue
		}
		c, err := checked(f, ext, hash)
		if err == nil {
			return c, nil
		}
		_ = f.Close() // the damage is the result, and nothing was written
		failure = fmt.Errorf("%w: %s: %w", ErrDamaged, hash, err)
	}
	return nil, failure
}
