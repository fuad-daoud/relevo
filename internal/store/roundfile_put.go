package store

import (
	"bytes"
	"fmt"
	"io"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// PutRoundFile saves one round file of a live binding directly, with no working
// copy in its directory: the artifacts relevo produces without
// ever writing bytes to the binding directory (a drift or diff patch, a
// consult's findings). It is a Tx method, so the state lock is already held.
//
// A path outside the binding's directory, a name without the round-file NNN-
// prefix, a mismatched NNN-, a relative path containing ".." and a round below
// 1 are refused with nothing written. A path inside a top-level NNN-<actor>/
// directory of the binding is accepted and the row's name is
// "NNN-<actor>/<rel>"; the first segment's NNN must equal round. A name with
// no live record is an ErrNotFound error, never a silent no-op: an unrecorded
// put would vanish, which is what writing a file never did.
func (t *Tx) PutRoundFile(name string, round int, path string, body []byte) error {
	return t.PutRoundFileFrom(name, round, path, bytes.NewReader(body))
}

// PutRoundFileFrom is PutRoundFile for contents that may be too large to hold in
// memory.
func (t *Tx) PutRoundFileFrom(name string, round int, path string, body io.Reader) error {
	file, ok := roundFileRel(t.s.Dir(name), path)
	if !ok {
		return fmt.Errorf("put round file %s: not a round file of binding %q", path, name)
	}
	if r, ok := roundOfFile(file); !ok || r != round {
		return fmt.Errorf("put round file %s: name %q is round %d, not %d", path, file, r, round)
	}
	if round < 1 {
		return fmt.Errorf("put round file %s: round %d is below 1", path, round)
	}

	d, err := t.s.dbForWrite()
	if err != nil {
		return err
	}
	cur, err := t.s.live(d, name)
	if err != nil {
		return err
	}
	if cur == nil {
		return fmt.Errorf("%s: %w", name, ErrNotFound)
	}

	files, err := t.files()
	if err != nil {
		return err
	}
	hash, size, err := files.Put(body)
	if err != nil {
		return err
	}
	return t.saveFiles(d, cur, []db.RoundFile{{Name: file, Round: round, Hash: hash, Bytes: size, MTime: time.Now()}}, false)
}
