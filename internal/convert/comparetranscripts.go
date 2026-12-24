package convert

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"slices"
)

// joined is a file made of many rows, as far as it was read.
type joined struct {
	sum  hash.Hash
	size int64
	says bool
}

func (j *joined) line(text []byte) {
	if j.sum == nil {
		j.sum = sha256.New()
	}
	_, _ = j.sum.Write(append(text, '\n')) // a hash takes everything
	j.size += int64(len(text)) + 1
}

// spoken are the two files the rows of one transcript became.
type spoken struct{ lines, shown joined }

// transcriptRows joins the rows of each transcript to the files they became.
func (c *comparer) transcriptRows(ctx context.Context, _ *crew, found func(oldFileBody)) error {
	all := map[string]*spoken{}
	for _, f := range c.old.files() {
		if err := queryEach(ctx, f.pool, func(row newRow) error {
			if f == c.old.local {
				// The shared file's row stands where both have one.
				if both, err := query(ctx, c.old.shared.pool, `SELECT 1 FROM transcript WHERE id = ?`, row["id"]); err != nil || len(both) > 0 {
					return err
				}
			}
			return c.spokenLine(row, all)
		}, `SELECT * FROM transcript ORDER BY owner_kind, owner_id, seq`); err != nil {
			return err
		}
	}
	for owner, p := range all {
		at, ok := c.homes[owner]
		if !ok {
			c.differ("transcript", owner, "", "its round is in no binding")
			continue
		}
		for _, f := range []struct {
			joined
			names []string
		}{{p.lines, []string{"transcript.jsonl", "runner.jsonl", "builder.jsonl"}}, {p.shown, []string{"transcript.txt"}}} {
			if !f.says {
				continue
			}
			b := oldFileBody{from: "transcript of round " + owner, binding: at.binding, round: at.number, mtime: at.when,
				hash: hex.EncodeToString(f.sum.Sum(nil)), size: f.size}
			for _, name := range f.names {
				b.names = append(b.names, fmt.Sprintf("%03d-%s", at.number, name))
			}
			found(b)
		}
	}
	return nil
}

func (c *comparer) spokenLine(row newRow, all map[string]*spoken) error {
	if row.text("owner_kind") != "round" {
		c.differ("transcript", row.text("id"), "", "is of no round")
		return nil
	}
	p := all[row.text("owner_id")]
	if p == nil {
		p = &spoken{}
		all[row.text("owner_id")] = p
	}
	line, err := plainCell(row, "record_json")
	if err != nil {
		return err
	}
	shown, err := plainCell(row, "rendered")
	if err != nil {
		return err
	}
	p.lines.says = p.lines.says || len(line) > 0
	p.lines.line(line)
	if len(shown) > 0 {
		p.shown.says = true
		p.shown.line(shown)
	}
	if row["ts"] != nil {
		c.dropped["times of transcript lines, which the lines say themselves"]++
	}
	return nil
}

func plainCell(row newRow, col string) ([]byte, error) {
	text, _ := cellString(row[col])
	codec, _ := row[col+"_codec"].(int64)
	plain, err := decodeColumn([]byte(text), int(codec))
	if err != nil {
		return nil, fmt.Errorf("transcript %s: %w", row.text("id"), err)
	}
	return slices.Clip(plain), nil
}
