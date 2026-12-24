package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/entry"
)

// rfc3339Nano is how a round file's mtime is stored: it keeps the file's own
// precision, and parsing accepts a shorter fraction.
const rfc3339Nano = time.RFC3339Nano

func formatMTime(t time.Time) string { return t.UTC().Format(rfc3339Nano) }

func parseMTime(s string) (time.Time, error) { return time.Parse(rfc3339Nano, s) }

// RoundFile is one file of a round: where it belongs, and the hash its contents
// are kept under in the files folder.
type RoundFile struct {
	Name  string
	Round int
	Hash  string
	Bytes int64
	MTime time.Time
}

// RoundFilePut makes f the binding's file of that name. The contents must be in
// the files folder already, flushed and held, because a row promises them.
//
// changed is whether the name now stands for other contents. Files are saved again
// whenever their mtime moved, and one that is only touched is no news to anybody.
func (t *Tx) RoundFilePut(bindingID string, f RoundFile) (changed bool, err error) {
	changed, _, err = t.roundFilePut(bindingID, f)
	return changed, err
}

// roundFilePut is RoundFilePut that also tells whether the row says anything else than
// it did, which a touch alone makes it do.
func (t *Tx) roundFilePut(bindingID string, f RoundFile) (changed, differs bool, err error) {
	news, err := t.touchRound(bindingID, f.Round)
	if err != nil {
		return false, false, err
	}
	was, known, err := t.RoundFileGet(bindingID, f.Name)
	if err != nil {
		return false, false, err
	}
	if _, err := t.exec(`INSERT INTO round_file (binding_id, name, round, hash, bytes, mtime) VALUES (?,?,?,?,?,?)
			ON CONFLICT (binding_id, name) DO UPDATE SET
				round = excluded.round, hash = excluded.hash, bytes = excluded.bytes, mtime = excluded.mtime`,
		bindingID, f.Name, f.Round, f.Hash, f.Bytes, formatMTime(f.MTime)); err != nil {
		return false, false, fmt.Errorf("db: round file put %s/%s: %w", bindingID, f.Name, mapBusy(err))
	}
	changed = was.Hash != f.Hash
	news.change(changed)
	same := known && was.Round == f.Round && was.Hash == f.Hash && was.Bytes == f.Bytes && was.MTime.Equal(f.MTime)
	return changed, !same, nil
}

const roundFileCols = `name, round, hash, bytes, mtime`

func scanRoundFile(s rowScanner) (RoundFile, error) {
	var f RoundFile
	var mtime string
	err := s.Scan(&f.Name, &f.Round, &f.Hash, &f.Bytes, &mtime)
	if err == nil {
		f.MTime, err = parseMTime(mtime)
	}
	return f, err
}

// RoundFileGet returns one file's row; ok is false when the binding has no file of
// that name, so "never saved" is told from a failure.
func (d *DB) RoundFileGet(bindingID, name string) (f RoundFile, ok bool, err error) {
	return roundFileGet(context.Background(), d.sqlDB, bindingID, name)
}

func (t *Tx) RoundFileGet(bindingID, name string) (f RoundFile, ok bool, err error) {
	return roundFileGet(t.ctx, t.conn, bindingID, name)
}

func roundFileGet(ctx context.Context, q queryer, bindingID, name string) (f RoundFile, ok bool, err error) {
	f, err = scanRoundFile(q.QueryRowContext(ctx,
		`SELECT `+roundFileCols+` FROM round_file WHERE binding_id = ? AND name = ?`, bindingID, name))
	if errors.Is(err, sql.ErrNoRows) {
		return RoundFile{}, false, nil
	}
	if err != nil {
		return RoundFile{}, false, fmt.Errorf("db: round file get %s/%s: %w", bindingID, name, mapBusy(err))
	}
	return f, true, nil
}

// RoundFileList returns every file of a binding, by name.
func (d *DB) RoundFileList(bindingID string) ([]RoundFile, error) {
	return readRoundFiles(context.Background(), d.sqlDB, bindingID,
		`SELECT `+roundFileCols+` FROM round_file WHERE binding_id = ? ORDER BY name ASC`)
}

// RoundFilesOf returns the files of one round by name.
func (d *DB) RoundFilesOf(bindingID string, round int) ([]RoundFile, error) {
	return roundFiles(context.Background(), d.sqlDB, bindingID, round)
}

func (t *Tx) RoundFilesOf(bindingID string, round int) ([]RoundFile, error) {
	return roundFiles(t.ctx, t.conn, bindingID, round)
}

// roundFilesQuery has its plus for the reason that roundEventsQuery has one.
const roundFilesQuery = `SELECT ` + roundFileCols + ` FROM round_file WHERE binding_id = ? AND round = ? ORDER BY +name ASC`

func roundFiles(ctx context.Context, q queryer, bindingID string, round int) ([]RoundFile, error) {
	return readRoundFiles(ctx, q, bindingID, roundFilesQuery, round)
}

func readRoundFiles(ctx context.Context, q queryer, bindingID, query string, args ...any) ([]RoundFile, error) {
	rows, err := q.QueryContext(ctx, query, append([]any{bindingID}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("db: round file list %s: %w", bindingID, mapBusy(err))
	}
	files, err := collectRows(rows, scanRoundFile)
	if err != nil {
		return nil, fmt.Errorf("db: round file list %s: %w", bindingID, mapBusy(err))
	}
	return files, nil
}

// NamedFiles returns the hash of every file that a round names.
func (d *DB) NamedFiles() ([]string, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), `SELECT DISTINCT hash FROM round_file`)
	if err != nil {
		return nil, fmt.Errorf("db: named files: %w", mapBusy(err))
	}
	out, err := collectRows(rows, scanString)
	if err != nil {
		return nil, fmt.Errorf("db: named files: %w", mapBusy(err))
	}
	return out, nil
}

// EntriesNaming returns where in the lists here a file is named, as heads with a list and a number
// alone. It leaves out what no other machine gets, see ListHeads.
func (d *DB) EntriesNaming(hash string) ([]entry.Head, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), `SELECT e.list, e.number FROM entry e JOIN list l ON l.id = e.list, json_each(e.files) f
		WHERE f.value = ? AND e.number <= COALESCE(l.ends_at, e.number) ORDER BY e.list, e.number`, hash)
	if err != nil {
		return nil, fmt.Errorf("db: entries with file %s: %w", hash, mapBusy(err))
	}
	out, err := collectRows(rows, func(s rowScanner) (h entry.Head, err error) {
		err = s.Scan(&h.List, &h.Number)
		return h, err
	})
	if err != nil {
		return nil, fmt.Errorf("db: entries with file %s: %w", hash, mapBusy(err))
	}
	return out, nil
}

// FileUsed reports whether any row names the file stored under hash, or an entry of another
// machine that waits for a version which can make rows of it.
func (d *DB) FileUsed(hash string) (bool, error) {
	var used bool
	if err := d.sqlDB.QueryRowContext(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM round_file WHERE hash = ?1)
			OR EXISTS (SELECT 1 FROM entry, json_each(entry.files) f WHERE applied = 0 AND f.value = ?1)`, hash).Scan(&used); err != nil {
		return false, fmt.Errorf("db: file used %s: %w", hash, mapBusy(err))
	}
	return used, nil
}
