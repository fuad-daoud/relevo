package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
)

// CollectedRound is one round that a server kept for this machine, with its files
// already arrived.
type CollectedRound struct {
	// RecordID is this machine's own binding, live or not.
	RecordID string
	Round    int
	ClosedAt time.Time
	// Row is the round as the server's history has it, nil when it has none.
	Row   *db.Round
	Files []db.RoundFile
	// Events are the round's log entries on the server, in order.
	Events []json.RawMessage
	// Old is set for a round from before the conversion.
	Old *OldRound
	// Manifest is everything the server said of the round. It is kept as a file beside
	// the others, as this machine's own entries may say less.
	Manifest []byte
}

// collectedManifest is the rest of the manifest's file name after the round's number.
const collectedManifest = "server-round.json"

var hashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// HasCollected reports whether everything the server had of a round was taken before. It
// needs no more of c than says which round that is.
func (s *Store) HasCollected(c CollectedRound) (bool, error) {
	files, err := s.SavedFiles(c.RecordID)
	return slices.ContainsFunc(files, func(f db.RoundFile) bool { return f.Name == c.manifestName() }), err
}

// manifestName is the file that keeps the manifest. Several records of a server can be of one
// old round here, and each has its own.
func (c CollectedRound) manifestName() string {
	name := fmt.Sprintf("%03d-%s", c.Round, collectedManifest)
	if c.Old != nil {
		name = strings.TrimSuffix(name, ".json") + "-" + c.Old.RecordID + ".json"
	}
	return name
}

// isManifest reports whether a file of a round keeps a manifest of it.
func isManifest(name string, round int) bool {
	return strings.HasPrefix(name, fmt.Sprintf("%03d-%s", round, strings.TrimSuffix(collectedManifest, ".json")))
}

// CheckRoundFile refuses a file of another machine's that could lead out of the round
// or of the files folder by its name or its hash. It takes every name that diskFiles
// gives a file, as one that is refused keeps its whole round on the server for good.
func CheckRoundFile(f db.RoundFile) error {
	if containsDotDot(f.Name) || strings.Contains(f.Name, "\x00") || path.IsAbs(f.Name) || path.Clean(f.Name) != f.Name {
		return fmt.Errorf("%q is not the name of a round's file", f.Name)
	}
	first, _, _ := strings.Cut(f.Name, "/")
	if n, ok := roundOfFile(first); !ok || n != f.Round {
		return fmt.Errorf("%q is not the name of a file of round %d", f.Name, f.Round)
	}
	if !hashRe.MatchString(f.Hash) || f.Bytes < 0 {
		return fmt.Errorf("%q has no hash or no size", f.Name)
	}
	return nil
}

// HasSaved reports whether the contents under hash are here and undamaged. It reads all
// of them.
func (s *Store) HasSaved(hash string) (bool, error) {
	return undamaged(s.OpenSaved(hash))
}

func undamaged(r io.ReadCloser, err error) (bool, error) {
	if errors.Is(err, filestore.ErrMissing) || errors.Is(err, filestore.ErrDamaged) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, r.Close()
}

// Arriving opens the arrival of a file from another machine where an earlier one
// stopped.
func (s *Store) Arriving(hash string, size int64) (*filestore.Partial, error) {
	d, err := s.dbForWrite()
	if err != nil {
		return nil, err
	}
	files, err := filestore.Open(db.FilesDir(d.Dir()))
	if err != nil {
		return nil, db.NotWritable(err)
	}
	return files.Partial(hash, size)
}

// TakeRound saves a collected round under this machine's own binding: the files, their
// index and the round's row, in one transaction. What has arrived only in part is an
// error, and nothing is saved then. Taking the same round again changes nothing.
//
// This machine's own file of a name stays what it is. One of the server's with other
// contents is kept beside it. The same goes for its own log: only a binding that is here
// for nothing but what it collects takes the server's. A round with Old is merged into the
// one here instead, see mergedFiles and mergedLog, and fills the columns that one has empty.
func (t *Tx) TakeRound(c CollectedRound) error {
	d, err := t.s.dbForWrite()
	if err != nil {
		return err
	}
	held, err := t.s.Copy(c.RecordID)
	if err != nil {
		return err
	}
	if err := t.settle(d, held, c.Round, false); err != nil {
		return err
	}
	files, err := t.files()
	if err != nil {
		return err
	}
	for _, f := range c.Files {
		if err := CheckRoundFile(f); err != nil {
			return err
		}
		if err := finish(files, f); err != nil {
			return err
		}
	}
	rows, err := d.RoundFileList(c.RecordID)
	if err != nil {
		return err
	}
	own := make(map[string]db.RoundFile, len(rows))
	for _, row := range rows {
		own[row.Name] = row
	}
	hash, size, err := files.Put(bytes.NewReader(c.Manifest))
	if err != nil {
		return err
	}
	var take []db.RoundFile
	if name := c.manifestName(); own[name].Hash != hash {
		take = append(take, db.RoundFile{Name: name, Round: c.Round, Hash: hash, Bytes: size, MTime: time.Now()})
	}
	theirs, log, err := t.s.addedBy(d, held, files, own, c)
	if err != nil {
		return err
	}
	take = append(take, theirs...)
	row := c.Row
	if row == nil {
		if row, err = c.rowOf(held.Binding); err != nil {
			return err
		}
	} else if !db.ValidOutcome(row.Outcome) {
		return fmt.Errorf("round %d: outcome %q: %w", c.Round, row.Outcome, db.ErrInvalid)
	}
	return d.Tx(func(tx *db.Tx) error {
		if log != nil {
			if err := tx.BindingSave(*log); err != nil {
				return err
			}
		}
		if err := tx.RoundTake(c.RecordID, c.Round, row, take); err != nil || c.Old == nil || c.Row == nil {
			return err
		}
		own, err := rowOfRound(tx, c.RecordID, c.Round)
		if err != nil {
			return err
		}
		return tx.BindingSave(db.BindingWrite{Binding: db.Binding{ID: c.RecordID}, Rounds: []db.Round{filledRow(*own, *row)}})
	})
}

// rowOfRound returns the row of a round, nil when it has none.
func rowOfRound(tx *db.Tx, recordID string, round int) (*db.Round, error) {
	rows, err := tx.Rounds(recordID)
	if i := slices.IndexFunc(rows, func(r db.Round) bool { return r.Number == round }); i >= 0 {
		return &rows[i], err
	}
	return nil, err
}

// addedBy returns the server's files under the names they get here, and what its log adds.
func (s *Store) addedBy(d *db.DB, held ArchivedBinding, files *filestore.Store, own map[string]db.RoundFile, c CollectedRound) ([]db.RoundFile, *db.BindingWrite, error) {
	if c.Old != nil {
		onDisk, err := s.diskNames(d, held, c.Round)
		if err != nil {
			return nil, nil, err
		}
		theirs, err := mergedFiles(files, own, onDisk, c)
		if err != nil {
			return nil, nil, err
		}
		log, err := s.mergedLog(d, held, c)
		return theirs, log, err
	}
	var theirs []db.RoundFile
	for _, f := range c.Files {
		if have, ok := own[f.Name]; ok {
			if have.Hash == f.Hash {
				continue
			}
			f.Name = besideOwn(f.Name)
		}
		theirs = append(theirs, f)
	}
	log, err := s.adoptedLog(d, held, c)
	return theirs, log, err
}

// adoptedLog is what a round adds to a binding that was made here only to collect it, nil
// for any other: its log, without which nothing here counts it as a round, and its number
// when it is the newest. The server only ever adds to a log, so of a round that was taken
// before, what follows its entries here is new. They are numbered as they come, because the
// rounds need not come in their order.
func (s *Store) adoptedLog(d *db.DB, held ArchivedBinding, c CollectedRound) (*db.BindingWrite, error) {
	b := held.Binding
	if !madeFor(held, d.Machine()) {
		return nil, nil
	}
	b.Round = max(b.Round, c.Round)
	row, err := s.rowOf(held.RecordID, b, 0)
	if err != nil {
		return nil, err
	}
	log, err := d.Events(held.RecordID, 0)
	if err != nil {
		return nil, err
	}
	w, last, taken := &db.BindingWrite{Binding: row}, 0, 0
	for _, e := range log {
		last = e.Seq
		if e.Round == c.Round {
			taken++
		}
	}
	for _, text := range c.Events[min(taken, len(c.Events)):] {
		last++
		e, err := ArrivedEvent(c.Round, last, string(text))
		if err != nil {
			return nil, err
		}
		w.Events = append(w.Events, e)
	}
	return w, nil
}

// besideOwn is the name of a server's file whose own name this machine uses for other
// contents.
func besideOwn(name string) string {
	number, rest, _ := strings.Cut(name, "-")
	return number + "-server-" + rest
}

// finish stores one file that has arrived, unless it is stored already. A damaged copy
// does not count: the server may be about to delete the only good one.
func finish(files *filestore.Store, f db.RoundFile) error {
	if ok, err := undamaged(files.Open(f.Hash)); err != nil || ok {
		return err
	}
	p, err := files.Partial(f.Hash, f.Bytes)
	if err != nil {
		return err
	}
	defer func() { _ = p.Close() }() // Finish flushed what it stored
	if p.Offset() != f.Bytes {
		return fmt.Errorf("%s: %d of %d bytes have arrived: %w", f.Name, p.Offset(), f.Bytes, io.ErrUnexpectedEOF)
	}
	return p.Finish()
}

// CollectProblem is why a server still keeps a finished round that this machine should
// have by now.
type CollectProblem struct {
	Server string `json:"server"`
	// Binding and Round are empty when the server could not even be asked.
	Binding string    `json:"binding,omitempty"`
	Round   int       `json:"round,omitempty"`
	Reason  string    `json:"reason"`
	Since   time.Time `json:"since"`
	// Unsettled says that nothing failed: something of the round is still written, on
	// the server or here.
	Unsettled bool `json:"unsettled,omitempty"`
}

const (
	collectProblemPrefix   = "collect.problem."
	collectUnsettledPrefix = "collect.unsettled."
)

// SetCollectProblem records the problem with a server, or with a nil p that there is
// none. One that stays keeps the time it began.
func (s *Store) SetCollectProblem(server string, p *CollectProblem) error {
	return s.setCollect(collectProblemPrefix+server, server, p)
}

// SetCollectUnsettled records the oldest round of a server that has not settled, or with
// a nil p that there is none. It has a place of its own, as its wait is a long one: a
// server that is out of reach for an hour must not begin it anew.
func (s *Store) SetCollectUnsettled(server string, p *CollectProblem) error {
	if p != nil {
		next := *p
		next.Unsettled = true
		p = &next
	}
	return s.setCollect(collectUnsettledPrefix+server, server, p)
}

func (s *Store) setCollect(key, server string, p *CollectProblem) error {
	d, err := s.dbForWrite()
	if err != nil {
		return err
	}
	raw, ok, err := d.KVGet(key)
	if err != nil {
		return err
	}
	if p == nil {
		if !ok {
			return nil
		}
		return d.KVDelete(key)
	}
	next := *p
	next.Server = server
	var was CollectProblem
	if ok && json.Unmarshal(raw, &was) == nil && was.Binding == next.Binding && was.Round == next.Round {
		next.Since = was.Since
		if next == was {
			return nil
		}
	}
	body, err := json.Marshal(next)
	if err != nil {
		return err
	}
	return d.KVPut(key, body)
}

// CollectProblems returns the problem of each server that has one, by server, and after
// those the round of each that has not settled.
func (s *Store) CollectProblems() ([]CollectProblem, error) {
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return nil, err
	}
	keys, err := d.KVKeys(collectProblemPrefix)
	if err != nil {
		return nil, err
	}
	unsettled, err := d.KVKeys(collectUnsettledPrefix)
	if err != nil {
		return nil, err
	}
	var out []CollectProblem
	for _, key := range append(keys, unsettled...) {
		raw, ok, err := d.KVGet(key)
		if err != nil {
			return nil, err
		}
		var p CollectProblem
		if ok && json.Unmarshal(raw, &p) == nil {
			out = append(out, p)
		}
	}
	return out, nil
}

// CollectServers returns every server that ran rounds for this machine, by name,
// whether their bindings are still live or not.
func (s *Store) CollectServers() ([]string, error) {
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return nil, err
	}
	return d.ServersUsed(s.owner)
}
