package convert

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// documentKeys names the kv documents that held a table's rows before it
// existed. v0.27.3 moves the first of each pair when it starts and never
// looks at the served one.
var documentKeys = map[string][]string{
	"availability_event": {"availability", "serve.availability"},
	"latency_sample":     {"latency", "serve.latency"},
}

// The two documents' JSON. The fields, their order and their tags are part of
// a row's id, which is made from an entry encoded again.
type (
	availabilityEntry struct {
		At       time.Time `json:"at"`
		Kind     string    `json:"kind"`
		Provider string    `json:"provider"`
		Account  string    `json:"account,omitempty"`
		Token    string    `json:"token,omitempty"`
		Source   string    `json:"source"`
		Binding  string    `json:"binding,omitempty"`
		Note     string    `json:"note,omitempty"`
		Since    time.Time `json:"since,omitzero"`
	}
	latencyEntry struct {
		At      time.Time `json:"at"`
		Token   string    `json:"token"`
		Host    string    `json:"host"`
		TTFTMS  int64     `json:"ttft_ms"`
		TotalMS int64     `json:"total_ms"`
		Err     string    `json:"err,omitempty"`
	}
)

// eachInDocuments hands out the rows still inside a document, under the ids
// v0.27.3 would give them. A move that was killed before it deleted the
// document has written some already: those are repeats.
func (r *oldReader) eachInDocuments(ctx context.Context, t *oldTable, count *oldCount, fn func(oldRow) error) error {
	seen := map[string]bool{}
	for _, key := range documentKeys[t.name] {
		value, ok, err := r.kvValue(ctx, key)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		rows, err := r.documentRows(t, value)
		if err != nil {
			return fmt.Errorf("read the document %s: %w", key, err)
		}
		for _, row := range rows {
			count.Documents++
			id := row.cell("id").(string)
			there, err := r.hasRow(ctx, t, id)
			if err != nil {
				return err
			}
			if there || seen[id] {
				count.Repeats = append(count.Repeats, oldRepeat{Table: t.name, Key: row.keyText()})
				continue
			}
			seen[id] = true
			if err := fn(row); err != nil {
				return err
			}
		}
	}
	return nil
}

// kvValue reads one kv row where the old version does: the local file first.
func (r *oldReader) kvValue(ctx context.Context, key string) (value []byte, ok bool, err error) {
	for _, f := range []*oldFile{r.local, r.shared} {
		if f == nil {
			continue
		}
		err := f.pool.QueryRowContext(ctx, `SELECT value_json FROM kv WHERE key = ?`, key).Scan(&value)
		if err == nil {
			return value, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, false, fmt.Errorf("read kv %s of %s: %w", key, f.path, err)
		}
	}
	return nil, false, nil
}

func (r *oldReader) hasRow(ctx context.Context, t *oldTable, id string) (bool, error) {
	for _, f := range r.files() {
		var has bool
		if err := f.pool.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "`+t.name+`" WHERE id = ?)`, id).Scan(&has); err != nil {
			return false, fmt.Errorf("read %s of %s: %w", t.name, f.path, err)
		}
		if has {
			return true, nil
		}
	}
	return false, nil
}

// documentRows returns a document's entries as the table's rows, oldest first.
func (r *oldReader) documentRows(t *oldTable, value []byte) ([]oldRow, error) {
	var rows []oldRow
	add := func(at time.Time, entry any, cells ...any) error {
		id, err := documentRowID(r.self, t.name, at, entry)
		if err != nil {
			return err
		}
		rows = append(rows, oldRow{table: t, cells: append([]any{id, at.UnixMilli()}, append(cells, r.self)...)})
		return nil
	}
	switch t.name {
	case "availability_event":
		var doc struct {
			Events []availabilityEntry `json:"events"`
		}
		if err := decodeDocument(value, &doc); err != nil {
			return nil, err
		}
		sort.SliceStable(doc.Events, func(i, j int) bool { return doc.Events[i].At.Before(doc.Events[j].At) })
		for _, e := range doc.Events {
			var since any
			if !e.Since.IsZero() {
				since = e.Since.UnixMilli()
			}
			if err := add(e.At, e, e.Kind, e.Provider, e.Account, e.Token, e.Source, e.Binding, e.Note, since); err != nil {
				return nil, err
			}
		}
	case "latency_sample":
		var doc struct {
			Samples []latencyEntry `json:"samples"`
		}
		if err := decodeDocument(value, &doc); err != nil {
			return nil, err
		}
		sort.SliceStable(doc.Samples, func(i, j int) bool { return doc.Samples[i].At.Before(doc.Samples[j].At) })
		for _, s := range doc.Samples {
			if err := add(s.At, s, s.Token, s.Host, s.TTFTMS, s.TotalMS, s.Err); err != nil {
				return nil, err
			}
		}
	}
	return rows, nil
}

// decodeDocument refuses a field it has no place for, and text after the
// document, instead of dropping them.
func decodeDocument(value []byte, into any) error {
	dec := json.NewDecoder(bytes.NewReader(value))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("%w: %w", errOldValue, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("text after the document: %w", errOldValue)
	}
	return nil
}

// documentRowID is the id v0.27.3 gives a moved entry: a ULID of the entry's
// time and the head of a hash of what it says, so that moving it twice makes
// one row.
func documentRowID(origin, table string, at time.Time, entry any) (string, error) {
	text, err := json.Marshal(entry)
	if err != nil {
		return "", fmt.Errorf("encode an entry of %s: %w", table, err)
	}
	var id [16]byte
	binary.BigEndian.PutUint64(id[:8], uint64(at.UnixMilli())<<16)
	sum := sha256.Sum256([]byte(origin + table + string(text)))
	copy(id[6:], sum[:10])
	return db.EncodeULID(id), nil
}
