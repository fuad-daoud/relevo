package convert

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// fingerprint is what one old file was when it was converted. It tells later whether
// an old version wrote to it since.
type fingerprint struct {
	Name   string    `json:"name"`
	Size   int64     `json:"size"`
	MTime  time.Time `json:"mtime"`
	SHA256 string    `json:"sha256"`
}

// The keys of store_meta that say the stores are whole and what they were made from.
const (
	convertedAtKey   = "converted_at"
	convertedFromKey = "converted_from"
)

// sideFiles are the endings of what SQLite keeps beside a database.
var sideFiles = []string{"", "-wal", "-shm"}

func fingerprints(old *oldReader) ([]fingerprint, error) {
	var out []fingerprint
	for _, name := range []string{oldSharedFile, oldLocalFile} {
		for _, side := range sideFiles {
			one, err := fingerprintOf(filepath.Join(old.root, name+side))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("read the old database: %w", err)
			}
			out = append(out, one)
		}
	}
	return out, nil
}

func fingerprintOf(path string) (fingerprint, error) {
	f, err := os.Open(path)
	if err != nil {
		return fingerprint{}, err
	}
	defer func() { _ = f.Close() }() // it was only read
	info, err := f.Stat()
	if err != nil {
		return fingerprint{}, err
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return fingerprint{}, err
	}
	return fingerprint{filepath.Base(path), info.Size(), info.ModTime().UTC(), hex.EncodeToString(sum.Sum(nil))}, nil
}

func sameFingerprints(before, after []fingerprint) error {
	if len(before) != len(after) {
		return fmt.Errorf("%d files before and %d after: %w", len(before), len(after), errOldChanged)
	}
	for i, was := range before {
		if is := after[i]; was.Name != is.Name || was.Size != is.Size || was.SHA256 != is.SHA256 || !was.MTime.Equal(is.MTime) {
			return fmt.Errorf("%s: %w", was.Name, errOldChanged)
		}
	}
	return nil
}

// mark says in the stores that they are whole.
func mark(ctx context.Context, dir string, from []fingerprint, now time.Time) error {
	raw, err := json.Marshal(from)
	if err != nil {
		return fmt.Errorf("mark the stores: %w", err)
	}
	pool, err := db.OpenRaw(db.SharedPath(dir))
	if err != nil {
		return fmt.Errorf("mark the stores: %w", err)
	}
	// An interruption in the middle of it could be reported although the mark is there.
	_, err = pool.ExecContext(context.WithoutCancel(ctx), `INSERT INTO store_meta (key, value) VALUES (?, ?), (?, ?)`,
		convertedAtKey, now.Format(newTime), convertedFromKey, string(raw))
	if err := errors.Join(err, pool.Close()); err != nil {
		return fmt.Errorf("mark the stores: %w", err)
	}
	return nil
}

// settle moves what is left in the log of a database into its file, so the file
// alone is whole, and waits until the disk has it.
func settle(ctx context.Context, path string) error {
	pool, err := db.OpenRaw(path)
	if err != nil {
		return err
	}
	var busy, pages, moved int
	err = pool.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &pages, &moved)
	if err == nil && busy != 0 {
		err = errors.New("something else uses it")
	}
	if err := errors.Join(err, pool.Close()); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// flushFolder makes the names in a folder outlast a power cut. Windows refuses to
// flush one.
func flushFolder(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
