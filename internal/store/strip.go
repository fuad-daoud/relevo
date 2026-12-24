package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/reporttail"
)

// stripAgain takes the relevo block out of a reader's output that was saved without it. The
// close changes the working copy only after it is saved, so a process that dies in between
// leaves the block there, and the next save of the round would bring it back. Every save of
// a closed round comes here first.
//
// One that fails is a warning: the files of the round are saved all the same.
func (t *Tx) stripAgain(d *db.DB, cur *stored, round int) {
	if cur.b.Shape != ShapeReader {
		return
	}
	files, err := t.s.roundFilesOfDir(cur.b.Name, round)
	failed := []error{err}
	for _, f := range files {
		if strings.HasSuffix(f.name, ".md") {
			failed = append(failed, t.s.stripSaved(d, cur, f))
		}
	}
	if err := errors.Join(failed...); err != nil {
		slog.Warn("save: reader output not stripped", "binding", cur.b.Name, "round", round, "err", err)
	}
}

// stripSaved strips f if its row says that it was saved without its block.
func (s *Store) stripSaved(d *db.DB, cur *stored, f diskRoundFile) error {
	row, known, err := d.RoundFileGet(cur.row.ID, f.name)
	if err != nil || !known {
		return err
	}
	root, err := s.outRootIfAny(cur.b.Name)
	if err != nil {
		return err
	}
	if root != nil {
		defer func() { _ = root.Close() }()
	}
	disk, _, err := s.openDisk(root, cur.b.Name, f.path)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(disk)
	_ = disk.Close() // it was only read
	if err != nil {
		return err
	}
	stripped := reporttail.StripTail(body)
	sum := sha256.Sum256(stripped)
	if len(stripped) == len(body) || hex.EncodeToString(sum[:]) != row.Hash {
		return nil
	}
	return s.rewriteDisk(root, cur.b.Name, f.path, stripped)
}

// rewriteDisk replaces the contents of a round file that openDisk has just opened, by
// something shorter.
func (s *Store) rewriteDisk(root *os.Root, binding, path string, body []byte) error {
	if rel, under := s.outRelOf(binding, path); under {
		return RewriteSaved(root, rel, body)
	}
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return RewriteSaved(dir, filepath.Base(path), body)
}

// RewriteSaved makes the working copy of a file say what was saved of it, and leaves it
// the time it had, which is the one its row has. With another time the copy would count as
// just written again: a server would hold its round back, and the next pass would save it
// once more and take back what a client confirmed.
func RewriteSaved(root *os.Root, name string, body []byte) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s: %w", filepath.Join(root.Name(), name), errNotRegular)
	}
	f, err := root.OpenFile(name, os.O_WRONLY|noFollow, 0)
	if err != nil {
		return err
	}
	if err := Rewrite(f, body); err != nil {
		return err
	}
	return root.Chtimes(name, time.Time{}, info.ModTime())
}

// Rewrite gives an open file other contents and closes it. It cuts the file last, so that a
// process that dies in it never leaves an empty one.
func Rewrite(f *os.File, body []byte) error {
	_, err := f.Write(body)
	if err == nil {
		err = f.Truncate(int64(len(body)))
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
