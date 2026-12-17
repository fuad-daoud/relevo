package convert

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sync"
	"unicode/utf8"
)

// oldFileBody is one body the old data holds and where it must be found.
type oldFileBody struct {
	from    string // the old table and key, or the path, to name it by
	binding string
	round   int
	// names are those it may have, the first before all others. A name may have
	// .history in it as well when another file has the first.
	names []string
	exact bool // only the first name will do, unless it is no UTF-8
	mtime any
	hash  string
	size  int64
}

// compareFiles hashes every old body and looks for it under its binding and name, and
// then opens and hashes every stored file a row names.
func (c *comparer) compareFiles(ctx context.Context) error {
	c.looked["round_file"] = true
	c.progress("comparing the files with the old ones")
	claimed := map[string]*claim{}
	var mu sync.Mutex
	jobs := newCrew()
	found := func(b oldFileBody) {
		mu.Lock()
		defer mu.Unlock()
		c.findFile(b, claimed)
	}
	for _, part := range []func(context.Context, *crew, func(oldFileBody)) error{c.fileRows, c.artifactRows, c.transcriptRows, c.diskFiles} {
		if err := part(ctx, jobs, found); err != nil {
			return errors.Join(err, jobs.wait())
		}
	}
	if err := jobs.wait(); err != nil {
		return err
	}
	// findFile held the length of each claimed row to the old body.
	byHash := map[string]int64{}
	for id, names := range c.files {
		for name, got := range names {
			if by := claimed[id+"/"+name]; by == nil {
				c.differ("round_file", rowText(id, name), "", whatExtra)
			} else if !by.timed {
				c.differ("round_file", rowText(id, name), "mtime", whatOther)
			}
			byHash[got.text("hash")], _ = got["bytes"].(int64)
		}
	}
	return c.storedFiles(byHash)
}

// claim is which old bodies a row was found to stand for.
type claim struct{ timed bool }

// findFile looks for the row of an old body. The row must be under the body's own
// binding and round, and one that clashed is told by .history in its name.
func (c *comparer) findFile(b oldFileBody, claimed map[string]*claim) {
	have := c.files[b.binding]
	if _, ok := c.bindings[b.binding]; !ok {
		c.differ("round_file", b.from, "", "is of no binding")
		return
	}
	for i, name := range b.names {
		// Two names that are no UTF-8 can become one, and then one has .history in it.
		b.exact = b.exact && utf8.ValidString(name)
		b.names[i] = storedAs(name)
	}
	wrong := whatMissing
	for _, name := range b.mayBeCalled(have) {
		got := have[name]
		if got.text("hash") != b.hash {
			if slices.Contains(b.names, name) {
				wrong = "has other contents than the old file"
			}
			continue
		}
		by := claimed[b.binding+"/"+name]
		if by == nil {
			by = &claim{}
			claimed[b.binding+"/"+name] = by
		}
		// A name that stands for several old bodies has the time of one of them, and
		// of the old row of that very name if there is one.
		right := sameStored(got["mtime"], b.mtime)
		by.timed = by.timed || right
		if b.exact && !right {
			c.differ("round_file", rowText(b.binding, name), "mtime", whatOther)
		}
		c.row("round_file", rowText(b.binding, name), got, map[string]any{"binding_id": b.binding, "name": name, "round": int64(b.round),
			"hash": b.hash, "bytes": b.size, "mtime": rule(func(any) bool { return true })})
		return
	}
	c.differ("round_file", rowText(b.binding, b.names[0]), "", wrong+", "+b.from)
}

// mayBeCalled lists the names there are that can be this body's: its own ones, and then
// those made of one that another file has. Where no file has the name, one that only looks
// as if it had clashed is no place for this body, whose own name would be lost.
func (b *oldFileBody) mayBeCalled(have map[string]newRow) []string {
	if b.exact {
		return b.names[:1]
	}
	var own, made []string
	for _, name := range slices.Sorted(maps.Keys(have)) {
		was := clashed.ReplaceAllString(name, "$1")
		if _, taken := have[was]; slices.Contains(b.names, name) {
			own = append(own, name)
		} else if taken && slices.Contains(b.names, was) {
			made = append(made, name)
		}
	}
	return append(own, made...)
}

// clashed matches what a name got in front of its extension because another file had the
// name.
var clashed = regexp.MustCompile(`\.history\d*(\.[^./]*)$|\.history\d*$`)

func fileTimeOf(v any) any {
	if text, _ := cellString(v); v == nil || text == "" {
		return yearOne
	}
	return v
}

func (c *comparer) fileRows(ctx context.Context, jobs *crew, found func(oldFileBody)) error {
	n := 0
	_, err := c.old.each(ctx, "round_file", func(row oldRow) error {
		if n++; n%5000 == 0 {
			c.progress(fmt.Sprintf("compared %d files", n))
		}
		stored, _ := row.cell("body").([]byte)
		if text, ok := row.cell("body").(string); ok {
			stored = []byte(text)
		}
		codec, _ := row.cell("body_codec").(int64)
		round, _ := row.cell("round").(int64)
		b := oldFileBody{from: "round_file " + row.keyText(), binding: cellOf(row, "record_id"), round: int(round),
			names: []string{cellOf(row, "name")}, exact: true, mtime: fileTimeOf(row.cell("mtime"))}
		if row.cell("sealed_at") != nil && cellOf(row, "sealed_at") != "" {
			c.dropped["times at which files were saved, which nothing reads"]++
		}
		return jobs.run(len(stored), func() error {
			plain, err := decodeColumn(stored, int(codec))
			if err != nil {
				return fmt.Errorf("%s: %w", b.from, err)
			}
			b.hash, b.size = digestOf(plain)
			found(b)
			return nil
		})
	})
	return err
}

func digestOf(body []byte) (string, int64) {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), int64(len(body))
}

func (c *comparer) artifactRows(ctx context.Context, _ *crew, found func(oldFileBody)) error {
	_, err := c.old.each(ctx, "artifact", func(row oldRow) error {
		at, ok := c.homes[cellOf(row, "round_id")]
		if !ok {
			c.differ("artifact", row.keyText(), "", "its round is in no binding")
			return nil
		}
		kind, consult := cellOf(row, "kind"), cellOf(row, "consult_id")
		ending := kind + ".md"
		switch kind {
		case "diff", "drift":
			ending = kind + ".patch"
		case "gate_log":
			ending = "gate.log"
		}
		if consult != "" {
			ending = consult + "-" + ending
		}
		b := oldFileBody{from: "artifact " + row.keyText(), binding: at.binding, round: at.number, names: []string{fmt.Sprintf("%03d-%s", at.number, ending)},
			mtime: fileTimeOf(row.cell("captured_at"))}
		if kind == "prompt" && consult == "" {
			b.names = append(b.names, fmt.Sprintf("%03d-plan.md", at.number))
		}
		b.hash, b.size = digestOf([]byte(cellOf(row, "text")))
		found(b)
		return nil
	})
	return err
}
