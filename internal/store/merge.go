package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
)

// maxWithin is the largest contents that are looked for inside of others. Larger ones are
// only compared with how the others begin.
const maxWithin = 32 << 20

// OldRound says which server's record an old round comes from. This machine may have the
// round too, with files and words that are not the same.
type OldRound struct {
	// Server names the server, or the machine that was one.
	Server string
	// RecordID is the server's binding.
	RecordID string
}

// madeFor reports whether machine made its binding only to keep what a server had.
func madeFor(held ArchivedBinding, machine string) bool {
	l := held.Binding.Link
	return l != nil && l.ID != "" && held.RecordID == KeptID(l.ID, machine)
}

// KeptID is the id of the binding that a machine makes only to keep what a server had. It is
// not the server's own: a server can be one of the paired machines, or this one, and there the
// two rows are in one database. The machine would then never store this one, but say it has it.
// Nor is it another machine's: one that was taken out may have left such a binding here, and
// nobody else can write to that.
func KeptID(served, machine string) string { return served + "K" + machine }

// mergedFiles gives each of the server's files a name beside the ones of the round here, and
// leaves out what is here already. Under one name the longer of two contents stays when it has
// all of the other, which was cut off, and else this machine's; the other one gets a name of
// its own. onDisk are the files whose names the next save gives to what lies there, so those
// keep them.
func mergedFiles(files *filestore.Store, own map[string]db.RoundFile, onDisk map[string]bool, c CollectedRound) ([]db.RoundFile, error) {
	taken := make(map[string]bool, len(own)+len(c.Files))
	for name := range own {
		taken[name] = true
	}
	for _, f := range c.Files {
		taken[f.Name] = true
	}
	beside := func(f db.RoundFile, ending string) db.RoundFile {
		name := f.Name + ending
		for n := 2; taken[name]; n++ {
			name = fmt.Sprintf("%s%s-%d", f.Name, ending, n)
		}
		taken[name], f.Name = true, name
		return f
	}
	var out []db.RoundFile
	for _, f := range c.Files {
		mine, ok := own[f.Name]
		if !ok {
			out = append(out, f)
			continue
		}
		if keptBeside(own, f) {
			continue
		}
		long, short := f, mine
		if mine.Bytes > f.Bytes {
			long, short = mine, f
		}
		all, err := within(files, long, short)
		if errors.Is(err, filestore.ErrDamaged) || errors.Is(err, filestore.ErrMissing) {
			all, err = false, nil // this machine's own: the server's has just been checked
		}
		switch {
		case err != nil:
			return nil, fmt.Errorf("%s: %w", f.Name, err)
		case all && long == mine:
			out = append(out, beside(f, ".partial"))
		case all && !onDisk[f.Name]:
			out = append(out, beside(mine, ".partial"), f)
		default:
			out = append(out, beside(f, ".server-"+plainLabel(c.Old.Server)))
		}
	}
	return out, nil
}

// keptBeside reports whether the contents are here, under the file's name or one that a merge
// gave them.
func keptBeside(own map[string]db.RoundFile, f db.RoundFile) bool {
	for name, have := range own {
		rest, ok := strings.CutPrefix(name, f.Name)
		if ok && have.Hash == f.Hash && (rest == "" || strings.HasPrefix(rest, ".partial") || strings.HasPrefix(rest, ".server-")) {
			return true
		}
	}
	return false
}

// within reports whether short's contents are the start of long's, or anywhere in them.
func within(files *filestore.Store, long, short db.RoundFile) (yes bool, err error) {
	if long.Bytes == short.Bytes {
		return false, nil
	}
	whole, err := files.Open(long.Hash)
	if err != nil {
		return false, err
	}
	defer func() { _ = whole.Close() }() // it is only read
	part, err := files.Open(short.Hash)
	if err != nil {
		return false, err
	}
	defer func() { _ = part.Close() }()
	if short.Bytes > maxWithin {
		return begins(whole, part)
	}
	want, err := io.ReadAll(part)
	if err != nil {
		return false, err
	}
	// Each look has the end of the one before, so nothing is missed between two.
	buf := make([]byte, 0, 2*len(want)+1<<20)
	for {
		n, err := io.ReadFull(whole, buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if bytes.Contains(buf, want) {
			return true, nil
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		buf = buf[:copy(buf, buf[len(buf)-len(want):])]
	}
}

func begins(whole, part io.Reader) (bool, error) {
	a, b := make([]byte, 1<<20), make([]byte, 1<<20)
	for {
		n, err := io.ReadFull(part, b)
		if _, werr := io.ReadFull(whole, a[:n]); werr != nil && n > 0 {
			return false, werr
		}
		if !bytes.Equal(a[:n], b[:n]) {
			return false, nil
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// mergedLog is what the server's log of the round adds to the binding's: the entries that
// are not in it yet, after its last number. A binding that was made for them is on the newest
// round it has.
func (s *Store) mergedLog(d *db.DB, held ArchivedBinding, c CollectedRound) (*db.BindingWrite, error) {
	w := &db.BindingWrite{Binding: db.Binding{ID: held.RecordID}}
	kept := madeFor(held, d.Machine())
	if b := held.Binding; kept && b.Round < c.Round {
		b.Round = c.Round
		row, err := s.rowOf(held.RecordID, b, 0)
		if err != nil {
			return nil, err
		}
		w.Binding = row
	}
	log, err := d.Events(held.RecordID, 0)
	if err != nil {
		return nil, err
	}
	last, have := 0, map[string]int{}
	for _, e := range log {
		last = e.Seq
		if max(e.Round, 1) == c.Round {
			have[plainJSON([]byte(e.Entry))]++
		}
	}
	for _, text := range c.Events {
		if plain := plainJSON(text); have[plain] > 0 {
			have[plain]--
			continue
		}
		last++
		e, err := ArrivedEvent(c.Round, last, string(text))
		if err != nil {
			return nil, err
		}
		if !kept {
			e.Route = RouteCollected
		}
		w.Events = append(w.Events, e)
	}
	return w, nil
}

// RouteCollected is the route of an entry that a server had of an old round, in the log of the
// binding that sent it.
const RouteCollected = "collected"

// OwnLog is a log without what servers had of its old rounds. Those entries stand behind the
// newest round's, and say once more what the binding's own do: whoever takes the last of a
// kind for the newest, or adds up what they cost, reads this.
func OwnLog(log []LogEntry) []LogEntry {
	return slices.DeleteFunc(slices.Clone(log), func(e LogEntry) bool { return e.Route == RouteCollected })
}

// orElse is a round's row with what other says in every column that it leaves empty.
func orElse(r, other db.Round) db.Round {
	to, from := reflect.ValueOf(&r).Elem(), reflect.ValueOf(other)
	for i := range to.NumField() {
		f, more := to.Field(i), from.Field(i)
		empty := f.IsZero() || f.Kind() == reflect.Pointer && f.Elem().Kind() == reflect.String && f.Elem().Len() == 0
		if empty && !more.IsZero() {
			f.Set(more)
		}
	}
	return r
}

// filledRow is this machine's row of a round, with the server's word where it has none. Why
// the round waits for its owner, how it was started here and how often its builder changed are
// only this machine's to say.
func filledRow(own, server db.Round) db.Round {
	server.NeedsOwner, server.StartKind, server.Switches = nil, nil, 0
	out := orElse(own, server)
	if own.Outcome == db.OutcomeOpen {
		out.Outcome = server.Outcome
	}
	return out
}

// rowOf is the row of a round that no history has one for, from what else came of it. The other
// machines are told of a round only when it has a row.
func (c CollectedRound) rowOf(b Binding) (*db.Round, error) {
	log := make([]LogEntry, 0, len(c.Events))
	for i, text := range c.Events {
		e, err := EntryOf(db.Event{Seq: i + 1, Entry: string(text)})
		if err != nil {
			return nil, err
		}
		e.Round = c.Round
		log = append(log, e)
	}
	marked := slices.ContainsFunc(c.Files, func(f db.RoundFile) bool { return f.Name == doneName(c.Round) })
	row := RoundRow(b, log, c.Round, map[string]bool{doneName(c.Round): marked})
	if row.StartedAt.IsZero() {
		// Without a time it would begin now, and stand before every newer round.
		row.StartedAt = c.ClosedAt
	}
	return &row, nil
}

// plainJSON is the same text for the same value, however it was written down.
func plainJSON(text []byte) string {
	d := json.NewDecoder(bytes.NewReader(text))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return string(text)
	}
	out, err := json.Marshal(v)
	if err != nil {
		return string(text)
	}
	return string(out)
}

// diskNames are the names of a round's files that lie in the directory of a live binding.
func (s *Store) diskNames(d *db.DB, held ArchivedBinding, round int) (map[string]bool, error) {
	cur, err := s.live(d, held.Binding.Name)
	if err != nil || cur == nil || cur.row.ID != held.RecordID {
		return nil, err
	}
	files, err := s.roundFilesOfDir(held.Binding.Name, round)
	out := make(map[string]bool, len(files))
	for _, f := range files {
		out[f.name] = true
	}
	return out, err
}
