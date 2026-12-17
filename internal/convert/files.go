package convert

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
)

// origin is where a file of a round was kept.
type origin int

const (
	fromRows origin = iota
	fromDisk
	fromHistory
	fromStream
	fromRendered
)

// source is one body of the old data and the file it becomes.
type source struct {
	binding, name string
	round         int
	mtime         string
	// hash is the one the old row gave, if any.
	hash string
	from origin
	// open hands out the body. held is how much memory it takes until it is read.
	open func() (io.Reader, error)
	held int
}

// savedFile is a source whose contents are on the disk.
type savedFile struct {
	source
	filestore.Saved
}

// saveFiles puts every body into the files folder and says which row names which.
func (b *builder) saveFiles(ctx context.Context) ([]savedFile, error) {
	store, err := filestore.Open(db.FilesDir(b.dir))
	if err != nil {
		return nil, err
	}
	release, err := store.Hold()
	if err != nil {
		return nil, err
	}
	defer release()
	var all []savedFile
	next, stop := iter.Pull2(b.sources(ctx))
	defer stop()
	room := newAllowance(heldAtOnce)
	saved, err := store.PutAll(func() (io.Reader, bool, error) {
		src, err, ok := next()
		if !ok || err != nil {
			return nil, false, err
		}
		body, err := src.open()
		if err != nil {
			return nil, false, fmt.Errorf("read %s of binding %s: %w", src.name, src.binding, err)
		}
		src.open = nil // it keeps the body alive
		all = append(all, savedFile{source: src})
		if len(all)%progressEvery == 0 {
			b.progress(fmt.Sprintf("saved %d files", len(all)))
		}
		return room.take(body, src.held), true, nil
	})
	if err != nil {
		return nil, err
	}
	for i := range all {
		all[i].Saved = saved[i]
		if all[i].hash != "" && all[i].hash != saved[i].Hash {
			b.rep.Changed[changeHash]++
			b.rep.note("file %s of binding %s has the hash %s, and its old row said %s", all[i].name, all[i].binding, saved[i].Hash, all[i].hash)
		}
	}
	return all, nil
}

const (
	progressEvery = 5000
	// heldAtOnce bounds the bodies read from the databases and not yet saved. One
	// larger than it is saved alone.
	heldAtOnce = 64 << 20
)

// allowance makes a reader of a large body wait until others were read.
type allowance struct {
	mu    sync.Mutex
	freed *sync.Cond
	left  int
	most  int
}

func newAllowance(n int) *allowance {
	a := &allowance{left: n, most: n}
	a.freed = sync.NewCond(&a.mu)
	return a
}

// take waits for room for n bytes, which the reader it returns gives back when it is
// closed. A frame is handed on as it is, because the store knows it by its type; a
// frame is small.
func (a *allowance) take(r io.Reader, n int) io.Reader {
	n = min(n, a.most)
	if n == 0 {
		return r
	}
	a.mu.Lock()
	for a.left < n {
		a.freed.Wait()
	}
	a.left -= n
	a.mu.Unlock()
	return &heldBody{Reader: r, done: func() {
		a.mu.Lock()
		a.left += n
		a.mu.Unlock()
		a.freed.Broadcast()
	}}
}

type heldBody struct {
	io.Reader
	done func()
}

func (h *heldBody) Close() error { h.done(); return nil }

// sources are all bodies, those first that stand when two have one name.
func (b *builder) sources(ctx context.Context) iter.Seq2[source, error] {
	return func(yield func(source, error) bool) {
		for _, part := range []func(context.Context, func(source) bool) error{
			b.rowFiles, b.looseFiles, b.artifacts, b.transcripts,
		} {
			more := true
			err := part(ctx, func(s source) bool { more = more && yield(s, nil); return more })
			if err != nil {
				yield(source{}, err)
				return
			}
			if !more {
				return
			}
		}
	}
}

// errStopped ends the reading of a table whose reader went away.
var errStopped = errors.New("nobody reads on")

// rowsUntil is each with a callback that can end it.
func (b *builder) rowsUntil(ctx context.Context, table string, fn func(oldRow) (bool, error)) error {
	_, err := b.old.each(ctx, table, func(row oldRow) error {
		more, err := fn(row)
		if err == nil && !more {
			return errStopped
		}
		return err
	})
	if errors.Is(err, errStopped) {
		return nil
	}
	return err
}

func (b *builder) rowFiles(ctx context.Context, yield func(source) bool) error {
	known := map[string]bool{}
	for _, m := range b.all {
		known[m.ID] = m.Record != nil
	}
	return b.rowsUntil(ctx, "round_file", func(row oldRow) (bool, error) {
		c := cellReader{row: row}
		src := source{binding: c.text("record_id"), name: c.text("name"), round: int(c.integer("round")), mtime: c.text("mtime"), hash: c.text("sha256")}
		if c.err != nil {
			return false, c.err
		}
		if !known[src.binding] {
			return false, orphanFile(row)
		}
		var err error
		if src.mtime, err = b.fileTime(row, src.mtime); err != nil {
			return false, err
		}
		body, err := row.body("body")
		if err != nil {
			return false, err
		}
		src.open, src.held = opened(body)
		if c.optional("sealed_at") != "" {
			b.rep.Dropped["times at which files were saved, which nothing reads"]++
		}
		b.rep.Counts["files: from rows"]++
		return yield(src), nil
	})
}

func orphanFile(row oldRow) error {
	return fmt.Errorf("%s %s belongs to nothing: %w", row.table.name, row.keyText(), errOldValue)
}

// fileTime keeps the time of a file with all its digits, as a file's own has them.
func (b *builder) fileTime(row oldRow, text string) (string, error) {
	if text == "" {
		b.rep.Changed[changeNoTime]++
		return noTime, nil
	}
	if _, err := parseOldTime(text); err != nil {
		return "", fmt.Errorf("%s %s: its time: %w", row.table.name, row.keyText(), err)
	}
	return text, nil
}

// opened reads a stored body. A frame goes into the store as it is.
func opened(body oldBody) (open func() (io.Reader, error), held int) {
	if body.Zstd {
		return func() (io.Reader, error) { return filestore.Packed(body.Stored), nil }, 0
	}
	return func() (io.Reader, error) { return bytes.NewReader(body.Stored), nil }, len(body.Stored)
}

// artifactNames are the names under which a round's files are read, where that is
// not the kind with .md after it.
var artifactNames = map[string]string{"diff": "diff.patch", "drift": "drift.patch", "gate_log": "gate.log"}

func artifactName(kind, consult string, round int) string {
	name, ok := artifactNames[kind]
	if !ok {
		name = kind + ".md"
	}
	if consult != "" {
		name = consult + "-" + name
	}
	return fmt.Sprintf("%03d-%s", round, name)
}

func (b *builder) artifacts(ctx context.Context, yield func(source) bool) error {
	return b.rowsUntil(ctx, "artifact", func(row oldRow) (bool, error) {
		c := cellReader{row: row}
		at, ok := b.rounds[c.text("round_id")]
		if !ok || at.binding == "" {
			return false, orphanFile(row)
		}
		text := c.bytes("text")
		src := source{binding: at.binding, round: at.number, from: fromHistory, held: len(text),
			name:  artifactName(c.text("kind"), c.optional("consult_id"), at.number),
			mtime: c.text("captured_at"), hash: c.text("sha256"),
			open: func() (io.Reader, error) { return bytes.NewReader(text), nil }}
		if c.err != nil {
			return false, c.err
		}
		var err error
		if src.mtime, err = b.fileTime(row, src.mtime); err != nil {
			return false, err
		}
		b.rep.Counts["files: from the history"]++
		return yield(src), nil
	})
}

// transcripts are what the history kept of a round's output: the lines of its
// stream, and the text they were shown as.
func (b *builder) transcripts(ctx context.Context, yield func(source) bool) error {
	owners, err := b.old.transcriptOwners(ctx)
	if err != nil {
		return err
	}
	for _, o := range owners {
		if o.timed > 0 {
			b.rep.Dropped["times of transcript lines, which the lines say themselves"] += o.timed
		}
		at, ok := b.rounds[o.id]
		if o.kind != ownerRound || !ok || at.binding == "" {
			return fmt.Errorf("the transcript of %s %s belongs to nothing: %w", o.kind, o.id, errOldValue)
		}
		for _, half := range []struct {
			col, ext string
			from     origin
			rows     int
		}{{"record_json", "jsonl", fromStream, o.lines}, {"rendered", "txt", fromRendered, o.rendered}} {
			if half.rows == 0 {
				continue
			}
			b.rep.Counts["files: from transcripts"]++
			if !yield(source{binding: at.binding, round: at.number, from: half.from, mtime: b.roundTime[o.id],
				name: fmt.Sprintf("%03d-transcript.%s", at.number, half.ext),
				open: func() (io.Reader, error) { return b.old.transcriptReader(ctx, o, half.col), nil }}) {
				return nil
			}
		}
	}
	return nil
}

// nameBook is which contents have which name of a binding already.
type nameBook struct {
	// hash is the contents by the name.
	hash map[string]string
	// aside are the contents that had to make way for others, by the name they had before.
	// A row may be called as if it had, so the numbers can have gaps.
	aside map[putAside]bool
}

type putAside struct{ name, hash string }

func (names nameBook) add(name, hash string) {
	names.hash[name] = hash
	if was := beforeClash(name); was != name {
		names.aside[putAside{was, hash}] = true
	}
}

// has reports whether a file that could be called name is there with these contents. What
// was put aside counts only while something has the name: else the name would be lost.
func (names nameBook) has(name, hash string) bool {
	is, taken := names.hash[name]
	return taken && (is == hash || names.aside[putAside{name, hash}])
}

// buildRoundFiles writes the rows that name the files. Of two with one name the
// first stands, and the other keeps its contents under a name of its own.
func (b *builder) buildRoundFiles(ctx context.Context, files []savedFile) error {
	books := map[string]nameBook{}
	for _, f := range files {
		if !utf8.ValidString(f.name) {
			// Before the names are compared, as two of them can become one.
			b.rep.Changed[changeText]++
			b.rep.note("a file of binding %s is called %q, which is no UTF-8", f.binding, f.name)
			f.name = strings.ToValidUTF8(f.name, "\uFFFD")
		}
		names, ok := books[f.binding]
		if !ok {
			names = nameBook{map[string]string{}, map[putAside]bool{}}
			books[f.binding] = names
		}
		name, same := names.nameFor(f)
		if same {
			b.rep.Changed[changeSameFile]++
			continue
		}
		if strings.Contains(name, historyMark) && name != f.name {
			b.rep.Changed[changeClash]++
		}
		names.add(name, f.Hash)
		b.rep.Counts["files"]++
		if err := b.shared.put(ctx, "round_file", values{"binding_id": f.binding, "name": name, "round": f.round, "hash": f.Hash,
			"bytes": f.Size, "mtime": f.mtime}); err != nil {
			return err
		}
	}
	return nil
}

// otherNames are the names under which the old version may have saved the same file.
func (f savedFile) otherNames() []string {
	switch {
	case f.from == fromHistory && f.name == fmt.Sprintf("%03d-prompt.md", f.round):
		return []string{fmt.Sprintf("%03d-plan.md", f.round)}
	case f.from == fromStream:
		return []string{fmt.Sprintf("%03d-runner.jsonl", f.round), fmt.Sprintf("%03d-builder.jsonl", f.round)}
	}
	return nil
}

// nameFor is the name f gets. same says its contents are there already, under any name f
// may have had.
func (names nameBook) nameFor(f savedFile) (name string, same bool) {
	others := f.otherNames()
	for _, name := range append(others, f.name) {
		if names.has(name, f.Hash) {
			return name, true
		}
	}
	first := f.name
	if _, newer := names.hash[first]; f.from == fromHistory && len(others) > 0 && !newer {
		// A prompt saved under its older name is read only while no file has the
		// newer one.
		if _, older := names.hash[others[0]]; older {
			first = others[0]
		}
	}
	name = first
	for n := 1; ; n++ {
		hash, ok := names.hash[name]
		if !ok || hash == f.Hash {
			return name, ok
		}
		name = historyName(first, n)
	}
}

const (
	changeSameFile = "files with the name and the contents of another, made one"
	changeClash    = "files with the name of another and other contents, kept with .history in the name"
)

const historyMark = ".history"

// historyName puts .history before the extension, with a number from the second on.
func historyName(name string, n int) string {
	mark := historyMark
	if n > 1 {
		mark += fmt.Sprint(n)
	}
	rest, ext := splitName(name)
	return rest + mark + ext
}

// beforeClash is the name historyName made this one of, and the name itself where it made
// none.
func beforeClash(name string) string {
	rest, ext := splitName(name)
	for _, of := range [][2]string{{rest, ext}, {name, ""}} {
		if was, ok := strings.CutSuffix(strings.TrimRight(of[0], "0123456789"), historyMark); ok {
			return was + of[1]
		}
	}
	return name
}

// splitName cuts a name in front of its last part's extension.
func splitName(name string) (rest, ext string) {
	dot := strings.LastIndexByte(name, '.')
	if dot < strings.LastIndexByte(name, '/') || dot < 0 {
		return name, ""
	}
	return name[:dot], name[dot:]
}

func parseOldTime(text string) (time.Time, error) {
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return at, fmt.Errorf("%w: %w", errOldValue, err)
	}
	return at, nil
}
