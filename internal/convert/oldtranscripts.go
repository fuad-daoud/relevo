package convert

import (
	"context"
	"database/sql"
	"fmt"
	"io"
)

// ownerRound is what a transcript belongs to. Those of sessions were removed by a
// migration of the old version.
const ownerRound = "round"

// transcriptOwner is something with a transcript, and how many of its rows hold a
// line, a rendered text and a time.
type transcriptOwner struct {
	kind, id               string
	lines, rendered, timed int
}

func (r *oldReader) transcriptOwners(ctx context.Context) ([]transcriptOwner, error) {
	var out []transcriptOwner
	at := map[[2]string]int{}
	for _, f := range r.files() {
		if err := ownersIn(ctx, f, r.repeatedIn(f), func(o transcriptOwner) {
			i, ok := at[[2]string{o.kind, o.id}]
			if !ok {
				i = len(out)
				at[[2]string{o.kind, o.id}] = i
				out = append(out, transcriptOwner{kind: o.kind, id: o.id})
			}
			out[i].lines, out[i].rendered, out[i].timed = out[i].lines+o.lines, out[i].rendered+o.rendered, out[i].timed+o.timed
		}); err != nil {
			return nil, fmt.Errorf("read transcript of %s: %w", f.path, err)
		}
	}
	return out, nil
}

// repeatedIn says which rows of f are in the shared file too, nil for none.
func (r *oldReader) repeatedIn(f *oldFile) func(context.Context, string) (bool, error) {
	if f == r.shared {
		return nil
	}
	return func(ctx context.Context, id string) (has bool, err error) {
		err = r.shared.pool.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM transcript WHERE id = ?)`, id).Scan(&has)
		return has, err
	}
}

func ownersIn(ctx context.Context, f *oldFile, repeated func(context.Context, string) (bool, error), fn func(transcriptOwner)) error {
	statement := `SELECT '', owner_kind, owner_id, SUM(length(record_json) > 0), SUM(length(rendered) > 0), SUM(ts IS NOT NULL)
		FROM transcript GROUP BY owner_kind, owner_id`
	if repeated != nil {
		statement = `SELECT id, owner_kind, owner_id, length(record_json) > 0, length(rendered) > 0, ts IS NOT NULL FROM transcript`
	}
	rows, err := f.pool.QueryContext(ctx, statement)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		var o transcriptOwner
		if err := rows.Scan(&id, &o.kind, &o.id, &o.lines, &o.rendered, &o.timed); err != nil {
			return err
		}
		if repeated != nil {
			if has, err := repeated(ctx, id); err != nil {
				return err
			} else if has {
				continue
			}
		}
		fn(o)
	}
	return rows.Err()
}

// transcriptReader reads one column of an owner's rows as a file with a line for
// each row. A row without a rendered text was shown as nothing, so it makes no line
// there. Rows are read one by one: a transcript can be larger than the memory.
func (r *oldReader) transcriptReader(ctx context.Context, o transcriptOwner, col string) io.ReadCloser {
	return &transcriptReader{ctx: ctx, old: r, files: r.files(), owner: o, col: col}
}

type transcriptReader struct {
	ctx   context.Context
	old   *oldReader
	files []*oldFile // those that were not read yet
	owner transcriptOwner
	col   string
	rows  *sql.Rows
	line  []byte
}

func (t *transcriptReader) Read(p []byte) (int, error) {
	for len(t.line) == 0 {
		if err := t.next(); err != nil {
			return 0, err
		}
	}
	n := copy(p, t.line)
	t.line = t.line[n:]
	return n, nil
}

// next reads the next row into line, and answers io.EOF after the last one.
func (t *transcriptReader) next() error {
	if t.rows == nil {
		if len(t.files) == 0 {
			return io.EOF
		}
		var err error
		t.rows, err = t.files[0].pool.QueryContext(t.ctx, `SELECT id, `+t.col+`, `+t.col+`_codec FROM transcript
			WHERE owner_kind = ? AND owner_id = ? ORDER BY seq`, t.owner.kind, t.owner.id)
		if err != nil {
			return fmt.Errorf("read transcript of %s: %w", t.files[0].path, err)
		}
	}
	if !t.rows.Next() {
		if err := t.rows.Err(); err != nil {
			return fmt.Errorf("read transcript of %s: %w", t.files[0].path, err)
		}
		_ = t.rows.Close() // it is at its end
		t.rows, t.files = nil, t.files[1:]
		return nil
	}
	var id string
	var stored []byte
	var codec int
	if err := t.rows.Scan(&id, &stored, &codec); err != nil {
		return fmt.Errorf("read transcript of %s: %w", t.files[0].path, err)
	}
	if repeated := t.old.repeatedIn(t.files[0]); repeated != nil {
		if has, err := repeated(t.ctx, id); err != nil || has {
			return err
		}
	}
	plain, err := decodeColumn(stored, codec)
	if err != nil {
		return fmt.Errorf("transcript %s: %w", id, err)
	}
	if len(plain) > 0 || t.col == "record_json" {
		t.line = append(plain, '\n')
	}
	return nil
}

func (t *transcriptReader) Close() error {
	if t.rows == nil {
		return nil
	}
	return t.rows.Close()
}
