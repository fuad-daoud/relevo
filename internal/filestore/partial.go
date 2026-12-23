package filestore

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Partial is a file arriving in pieces, possibly over several connections and
// several runs of relevo. What has arrived stays until Finish, or until it has not
// grown for a week.
//
// It takes the plain contents and never unpacks anything, so what another machine
// sends takes up what it sent, and never more than the file it said it would send.
type Partial struct {
	store  *Store
	hash   string
	size   int64
	file   *os.File
	offset int64
}

// Partial opens the arrival of hash where an earlier one stopped. size is that of
// the whole contents. An arrival that is already longer is not the file, so it
// starts again from nothing.
func (s *Store) Partial(hash string, size int64) (*Partial, error) {
	if err := checkHash(hash); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(s.temp(), hash+partExt), os.O_RDWR|os.O_CREATE, fileMode)
	if err != nil {
		return nil, fmt.Errorf("filestore: %w", err)
	}
	offset, err := f.Seek(0, io.SeekEnd)
	if err == nil && offset > size {
		if err = f.Truncate(0); err == nil {
			offset, err = f.Seek(0, io.SeekStart)
		}
	}
	if err != nil {
		_ = f.Close() // nothing was written
		return nil, fmt.Errorf("filestore: %w", err)
	}
	return &Partial{store: s, hash: hash, size: size, file: f, offset: offset}, nil
}

// Arrived is how much of hash an arrival that was not finished has left, without opening it.
func (s *Store) Arrived(hash string) (int64, error) {
	if err := checkHash(hash); err != nil {
		return 0, err
	}
	info, err := os.Stat(filepath.Join(s.temp(), hash+partExt))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("filestore: %w", err)
	}
	return info.Size(), nil
}

// Offset is how much has arrived, which is where the next piece starts.
func (p *Partial) Offset() int64 { return p.offset }

// Write adds the next piece. It goes to this Partial's own offset, not to the end
// of the file: two connections may be fetching one file, and then both write the
// same bytes to the same place instead of mixing theirs.
//
// A piece that would pass the size is refused whole with ErrWrongContents, so what
// is on the disk stays worth resuming.
func (p *Partial) Write(b []byte) (int, error) {
	if int64(len(b)) > p.size-p.offset {
		return 0, fmt.Errorf("%w: %s: more than its %d bytes", ErrWrongContents, p.hash, p.size)
	}
	n, err := p.file.Write(b)
	p.offset += int64(n)
	if err != nil {
		return n, fmt.Errorf("filestore: %w", err)
	}
	return n, nil
}

// Close stops for now and keeps what has arrived. It does nothing after Finish.
func (p *Partial) Close() error {
	if p.file == nil {
		return nil
	}
	err := p.file.Close()
	p.file = nil
	return err
}

// Finish stores what has arrived if it is what its hash says. If not, that is
// ErrWrongContents and the arrival starts again from nothing, as there is no
// telling which piece was wrong. After any other error it can be resumed.
//
// The caller keeps a Hold from here to the commit that names the file, as for Put.
//
// The check is made on the copy that is stored, because another Partial may still
// be writing to the file that arrived.
func (p *Partial) Finish() error {
	defer func() { _ = p.Close() }() // the copy is flushed, and this one is not kept
	if p.file == nil {
		return fmt.Errorf("filestore: finish %s: %w", p.hash, os.ErrClosed)
	}
	arrived := p.file.Name()
	f := &staged{}
	defer f.discard()
	if err := p.store.write(f, io.NewSectionReader(p.file, 0, p.offset)); err != nil {
		return fmt.Errorf("filestore: finish %s: %w", p.hash, err)
	}
	if f.Hash != p.hash {
		_ = p.Close()
		_ = os.Remove(arrived) // left behind, it only fails the next Finish the same way
		return fmt.Errorf("%w: %s", ErrWrongContents, p.hash)
	}
	err := p.store.place([]*staged{f})
	if err == nil {
		err = p.store.flushFolders([]Saved{f.Saved})
	}
	if err != nil {
		return fmt.Errorf("filestore: finish %s: %w", p.hash, err)
	}
	_ = p.Close()
	_ = os.Remove(arrived) // the file is stored, and sweep takes a leftover
	return nil
}
