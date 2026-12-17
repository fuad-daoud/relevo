package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/trail"
)

// roundBaseRe matches the basename of a round file: the NNN- prefix every file
// relevo writes for a round carries. It is also the rule for a round's
// artifact directory, one level under the binding dir.
var roundBaseRe = regexp.MustCompile(`^\d{3}-`)

// RoundFiles is what is in name's directory -- the flat round files and every
// file under its round artifact directories -- plus the sealed names in the
// database, sorted and de-duplicated. A reserved round-file name is never a
// disk round file, so it is listed only when a row holds it.
func (s *Store) RoundFiles(name string) ([]string, error) {
	seen := map[string]bool{}

	onDisk, err := s.regularDiskFiles(name)
	if err != nil {
		return nil, fmt.Errorf("read binding dir %q: %w", name, err)
	}
	for _, f := range onDisk {
		seen[f.name] = true
	}

	d, err := s.dbForRead()
	if err != nil {
		return nil, err
	}
	if d != nil {
		id, err := s.liveID(d, name)
		if err != nil {
			return nil, err
		}
		if id != "" {
			rows, err := d.RoundFileList(id)
			if err != nil {
				return nil, err
			}
			for _, f := range rows {
				seen[f.Name] = true
			}
		}
	}

	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

// RoundsOnDisk returns the round numbers present in name's directory, from its
// flat NNN-* files and from any NNN-* artifact directory holding at least one
// file, ascending; a round already sealed has none left.
func (s *Store) RoundsOnDisk(name string) ([]int, error) {
	files, err := s.regularDiskFiles(name)
	if err != nil {
		return nil, fmt.Errorf("read binding dir %q: %w", name, err)
	}

	seen := map[int]bool{}
	for _, f := range files {
		if f.round > 0 {
			seen[f.round] = true
		}
	}

	out := make([]int, 0, len(seen))
	for r := range seen {
		out = append(out, r)
	}
	sort.Ints(out)
	return out, nil
}

// Sealable reports whether the working copies of round's files can go: the
// round must be closed (round < b.Round) and nothing that still reads its
// files may be in flight. The blockers are the stream drain still owning the
// round, an unfinished consult of it, a gate run for it, an unsettled check
// run for it (its log streams into the round's files), and the binding's
// latest closed round (b.Round-1) while the binding is not DONE -- the mastermind
// was handed that round's report path, and a repair round's plan points at its
// plan and gate log.
//
// PID is deliberately not consulted for the drain: a builder that cleared its
// PID without being killed keeps flushing, and only the supervisor's exit
// trailer says it is really done.
func Sealable(b Binding, round int, streamDrained bool) bool {
	if round >= b.Round {
		return false
	}
	if round == b.Round-1 && b.State != StateDone {
		return false
	}
	if b.Builder.StreamRound == round && !streamDrained {
		return false
	}
	for _, c := range b.Consults {
		if c.Round == round && ConsultActive(c) {
			return false
		}
	}
	if b.GateRun != nil && b.GateRun.Round == round {
		return false
	}
	if b.CheckRun != nil && !b.CheckRun.Settled() && b.CheckRun.Round == round {
		return false
	}
	return true
}

// StreamDrained reports whether round's builder stream is fully consumed by
// the drain, so nothing more will be rendered into that round's builder log.
// Only the round the endpoint is currently draining can be undrained; every
// other round is vacuously drained.
//
// A missing stream is drained. Otherwise the stream is drained when the exit
// trailer is in its content and the cursor has reached EOF, or every byte past
// the cursor is a trailer line, or the trailer is present and the stream has been
// quiet for staleStreamAfter.
//
// Only the stream's end is read. The exit trailer is the supervisor's last
// write, so a bounded tail carries both it and the trailer lines the drain can
// still be waiting on; reading a builder's whole output every tick is what kept
// the daemon allocating megabytes a second. A cursor older than the tail cannot
// be spoken for by the lines the tail shows, so it falls through to the
// staleness rule rather than claiming a drained stream it cannot see.
func (s *Store) StreamDrained(b Binding, round int) bool {
	if round != b.Builder.StreamRound {
		return true
	}
	path := s.StreamPath(b.Name, round)
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}

	size := info.Size()
	start := size - streamTailBytes
	if start < 0 {
		start = 0
	}
	tail, err := readStreamTail(path, start, size)
	if err != nil {
		return false
	}
	if !bytes.Contains(tail, []byte("\n"+trail.ExitTrailer)) {
		return false
	}
	off := b.Builder.StreamOffset
	if off < 0 {
		off = 0
	}
	if off >= size {
		return true
	}
	if off >= start && trailerLinesOnly(string(tail[off-start:])) {
		return true
	}
	return time.Since(info.ModTime()) >= staleStreamAfter
}

// streamTailBytes is how much of a builder stream's end StreamDrained reads.
// A trailer plus its rusage line is a few hundred bytes; the allowance covers a
// builder that flushes a burst after the supervisor's exit marker.
const streamTailBytes = 64 << 10

// readStreamTail returns path's bytes from start to size, the end of a stream
// StreamDrained reasons over.
func readStreamTail(path string, start, size int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(f, size-start))
}

// staleStreamAfter is how long a stream that carries its exit trailer must go
// unwritten before StreamDrained stops waiting for the drain to catch up.
const staleStreamAfter = time.Hour

// trailerLinesOnly reports whether every line in s is one the supervisor's
// exit leaves behind: an empty line, or a rusage or exit trailer line.
func trailerLinesOnly(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, trail.ExitTrailer) ||
			strings.HasPrefix(line, trail.RusageTrailerPrefix) {
			continue
		}
		return false
	}
	return true
}

// ConsultActive reports whether a consult can still need its round's files:
// done and silent are terminal, spawning and running are not. The same
// boundary tells the daemon's tick whether the consult still needs a pass.
func ConsultActive(c Consult) bool {
	switch c.State {
	case ConsultDone, ConsultSilent:
		return false
	}
	return true
}

// SealRound saves every settled file of name's round and then removes the working
// copies, each only once the index holds the same hash. A name without a binding has
// nothing to seal.
func (t *Tx) SealRound(name string, round int) (int, error) {
	b, err := t.Load(name)
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	files, err := t.settledFiles(b, round)
	if err != nil {
		return 0, err
	}
	return t.sealFiles(name, round, files, false)
}

// sealFiles seals files, which are all of one round. With all, a file that cannot be
// opened fails the seal; without, it stays where it is and the others are sealed.
//
// A file's round_file name is its flat base, or "NNN-<actor>/<rel>" for a file
// under a round's artifact directory.
//
// A read or write error leaves every file in place and is returned, so the next
// pass retries, and saving the same contents again changes nothing. A removal error
// is logged, never returned: the seal itself succeeded. Non-NNN files are never
// sealed, and neither is a reserved round-file name: relevo authors those keys only
// as rows, so a file with one of those names is skipped by the walk and left where
// it is.
func (t *Tx) sealFiles(name string, round int, files []diskRoundFile, all bool) (int, error) {
	if len(files) == 0 {
		return 0, nil
	}

	d, err := t.s.dbForWrite()
	if err != nil {
		return 0, err
	}
	cur, err := t.s.live(d, name)
	if err != nil || cur == nil {
		return 0, err
	}

	t.stripAgain(d, cur, round)
	rows, err := t.putDisk(name, files, all)
	if err != nil {
		return 0, fmt.Errorf("seal %q: %w", name, err)
	}
	if err := t.saveFiles(d, cur, rows, true); err != nil {
		return 0, err
	}
	t.removeSaved(d, cur.row.ID, name, files)

	// The directories the removed files leave empty go bottom up. Remove never
	// removes a non-empty directory, so anything still in one stays.
	t.s.removeEmptyRoundDirs(name, round)
	if root, err := t.s.outRootIfAny(name); err == nil && root != nil {
		removePromptCopy(root, round)
		_ = root.Close()
	}
	return len(rows), nil
}

// removeSaved removes the working copies of files that were just saved and indexed.
// Each is read once more: one that was written to since it was saved is not what the
// index names, so it stays for the next pass.
func (t *Tx) removeSaved(d *db.DB, recordID, name string, files []diskRoundFile) {
	root, err := t.s.outRootIfAny(name)
	if err != nil {
		slog.Warn("seal: could not open the out dir", "binding", name, "err", err)
		return
	}
	if root != nil {
		defer func() { _ = root.Close() }()
	}
	for _, f := range files {
		same, err := t.s.isIndexed(d, recordID, root, name, f)
		if err == nil && same {
			err = t.s.sealRemove(root, name, f.path)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errNotRegular) {
			slog.Warn("seal: could not remove sealed round file", "binding", name, "file", f.name, "err", err)
		}
	}
}

// isIndexed reports whether f's row names exactly what is on the disk now.
func (s *Store) isIndexed(d *db.DB, recordID string, root *os.Root, name string, f diskRoundFile) (bool, error) {
	row, ok, err := d.RoundFileGet(recordID, f.name)
	if err != nil || !ok {
		return false, err
	}
	disk, _, err := s.openDisk(root, name, f.path)
	if err != nil {
		return false, err
	}
	defer func() { _ = disk.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, disk); err != nil {
		return false, err
	}
	return hex.EncodeToString(sum.Sum(nil)) == row.Hash, nil
}

// sealRemove removes a sealed round file, through the out/ root or raw like
// openDisk.
func (s *Store) sealRemove(root *os.Root, binding, path string) error {
	if rel, ok := s.outRelOf(binding, path); ok && root != nil {
		return root.Remove(rel)
	}
	return os.Remove(path)
}

// removeEmptyRoundDirs removes round's artifact directories under name once
// they are empty, bottom up, in both homes -- the binding directory and its
// out/ child -- with os.Remove: a directory that still holds an unsealed file
// -- a skipped symlink or dot-file -- is never removed.
func (s *Store) removeEmptyRoundDirs(name string, round int) {
	if entries, err := os.ReadDir(s.Dir(name)); err == nil {
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || !roundBaseRe.MatchString(e.Name()) {
				continue
			}
			if r, ok := roundOfFile(e.Name()); !ok || r != round {
				continue
			}
			removeEmptyDirsBelow(filepath.Join(s.Dir(name), e.Name()))
		}
	}
	// The out/ home goes through its root, so a directory swapped for a symlink
	// out of out/ is refused rather than descended.
	root, err := s.OutRoot(name)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	entries, err := rootReadDir(root, ".")
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || !roundBaseRe.MatchString(e.Name()) {
			continue
		}
		if r, ok := roundOfFile(e.Name()); !ok || r != round {
			continue
		}
		removeEmptyDirsBelowRoot(root, e.Name())
	}
}

// removeEmptyDirsBelowRoot removes dir's empty subdirectories and then dir
// itself, bottom up, through the out/ root: a directory swapped for a symlink
// that escapes the root is refused, and a directory that still holds a file is
// never removed. It never returns an error; a removal that fails is logged.
func removeEmptyDirsBelowRoot(root *os.Root, dir string) {
	entries, err := rootReadDir(root, dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			removeEmptyDirsBelowRoot(root, joinRel(dir, e.Name()))
		}
	}
	if derr := root.Remove(dir); derr != nil && !errors.Is(derr, fs.ErrNotExist) {
		slog.Warn("seal: could not remove empty round artifact dir", "dir", filepath.Join(root.Name(), filepath.FromSlash(dir)), "err", derr)
	}
}

// removeEmptyDirsBelow is removeEmptyDirsBelowRoot for the binding directory,
// skipping symlinks instead of refusing through the out/ root.
func removeEmptyDirsBelow(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.Type()&fs.ModeSymlink != 0 {
			continue
		}
		if e.IsDir() {
			removeEmptyDirsBelow(filepath.Join(dir, e.Name()))
		}
	}
	if derr := os.Remove(dir); derr != nil && !errors.Is(derr, fs.ErrNotExist) {
		slog.Warn("seal: could not remove empty round artifact dir", "dir", dir, "err", derr)
	}
}
