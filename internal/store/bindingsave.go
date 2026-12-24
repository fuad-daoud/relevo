package store

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// bindingSave is one save on its way to the database: what is stored, what it becomes,
// and the log entries and files that come with it. The files are in the files folder
// already, and held.
type bindingSave struct {
	s   *Store
	id  string
	cur *stored
	// row is nil for a save that adds to the binding and does not change it. b is the
	// binding either way.
	row     *db.Binding
	b       Binding
	entries []LogEntry
	files   []db.RoundFile
	// unsettled and settled are db.BindingWrite's.
	unsettled, settled []int
	// pass is whether the daemon's pass over the closed rounds saves this.
	pass bool
}

// saveBinding writes a binding with the entries that belong to the save, and returns it as
// it is stored and whether its row changed. A save that changes none of the row's fields
// and brings no entry writes at most the live document: a tick that advanced the cursor, a
// progress sample, and a served poll that gave the same view again are such saves. What
// decides is the content and not what the caller believes.
//
// A save that closes a round commits the rows of its files with it. bodies is
// SaveClose's.
func (t *Tx) saveBinding(b Binding, entries []LogEntry, bodies map[string][]byte) (saved Binding, changed bool, err error) {
	d, err := t.s.dbForWrite()
	if err != nil {
		return b, false, err
	}
	cur, err := t.s.live(d, b.Name)
	if err != nil {
		return b, false, err
	}
	if cur != nil && len(entries) == 0 && cur.keeps(b) {
		_, err := putLive(d, cur.row.ID, cur, b, false)
		return b, false, err
	}
	save, err := t.prepareSave(d, cur, b, nil)
	if err != nil {
		return b, false, err
	}
	save.entries = entries
	if err := t.putBodies(b.Name, save.files, bodies); err != nil {
		return b, false, err
	}
	if err := t.commitSave(d, save); err != nil {
		return b, false, err
	}
	t.s.syncRunners(d, save.id, save.b)
	return save.b, true, nil
}

// keeps reports whether the row of b is the stored one.
func (st *stored) keeps(b Binding) bool {
	doc, local, err := splitWith(b, st.version)
	if err != nil || string(doc) != st.row.Doc || string(local) != st.row.LocalDoc {
		return false
	}
	return b.Serve == nil || b.Serve.ClosedRound == st.row.ServedClosed
}

// prepareSave validates and stamps a binding, saves the files of the rounds it closes
// and writes its live fields. What is left is one transaction.
//
// siblings names the other bindings a create is about to write beside b, so a
// chain's members, none of which is stored yet, are exempt from the
// working-tree clash among themselves.
func (t *Tx) prepareSave(d *db.DB, cur *stored, b Binding, siblings []string) (*bindingSave, error) {
	b, err := t.s.stamped(b, siblings)
	if err != nil {
		return nil, err
	}
	id := b.RecordID
	if cur != nil {
		id = cur.row.ID
	} else if err := t.s.clearLeftover(d, b.Name); err != nil {
		return nil, err
	}
	if id == "" {
		id = db.NewID()
	}
	if err := t.s.ensureBindingDir(b.Name); err != nil {
		return nil, fmt.Errorf("create binding dir: %w", err)
	}
	save := &bindingSave{s: t.s, id: id, cur: cur, b: b}
	if cur != nil {
		save.files = t.closingRows(cur.b.Round, b)
	}
	version, err := putLive(d, id, cur, b, true)
	if err != nil {
		return nil, err
	}
	row, err := t.s.rowOf(id, b, version)
	if err != nil {
		return nil, err
	}
	save.row = &row
	return save, nil
}

// stamped validates a binding and fills in what every stored one has.
func (s *Store) stamped(b Binding, siblings []string) (Binding, error) {
	// A binding written by a newer relevo is read-only for this binary: its
	// rewrite would erase every field this relevo does not know.
	if b.Format > BindingFormat {
		return b, &ErrNewerFormat{Kind: "binding", Name: b.Name, Have: b.Format, Know: BindingFormat}
	}
	b.Format = StoredFormat(recordFormat(b))
	// The empty actor is builder, and is stored as the literal "builder" so a
	// record always names the actor its runner plays.
	if b.Role == "" {
		b.Role = "builder"
	}
	// The empty shape is a writer: a reader is always named when it is bound.
	// Every record therefore carries a shape, at every format.
	if b.Shape == "" {
		b.Shape = ShapeWriter
	}

	if err := s.ownName(b.Name); err != nil {
		return b, err
	}
	if b.CWD == "" {
		return b, errors.New("binding has no working directory")
	}
	if err := s.assertCWDFree(b, siblings); err != nil {
		return b, err
	}

	now := time.Now().UTC()
	if b.CreatedAt.IsZero() {
		b.CreatedAt = now
	}
	b.UpdatedAt = now
	if b.RoundCap == 0 {
		b.RoundCap = DefaultRoundCap
	}
	if b.RoundTimeoutMS == 0 {
		b.RoundTimeoutMS = defaultRoundMSecs
	}
	return b, nil
}

// rowOf is b's row: its two documents, and the fields that are columns beside them.
func (s *Store) rowOf(id string, b Binding, version uint64) (db.Binding, error) {
	doc, local, err := splitWith(b, version)
	if err != nil {
		return db.Binding{}, err
	}
	row := db.Binding{
		ID: id, Owner: s.owner, Name: b.Name,
		Feature: b.Feature, Ticket: b.Ticket,
		State: string(b.State), Round: b.Round,
		MasterMindID: b.MasterMindID, Server: b.Builder.Server,
		CreatedAt: b.CreatedAt, UpdatedAt: b.UpdatedAt,
		Doc: string(doc), LocalDoc: string(local), CWD: b.CWD,
	}
	if b.Link != nil {
		row.LinkMachine, row.LinkID = b.Link.Installation, b.Link.ID
	}
	if b.Serve != nil {
		row.ServedClosed = b.Serve.ClosedRound
	}
	return row, nil
}

// commit writes the save: the row, the entries, the files and the rows of the rounds
// that any of them is about, which are computed here, from the log they commit with.
func (v *bindingSave) commit(tx *db.Tx) error {
	w := db.BindingWrite{Binding: db.Binding{ID: v.id}, Files: v.files, Unsettled: v.unsettled, Settled: v.settled}
	if v.row != nil {
		w.Binding = *v.row
		if err := v.placeIn(tx, &w); err != nil {
			return err
		}
	}
	added, events, err := v.encode(tx)
	if err != nil {
		return err
	}
	w.Events = events

	change := roundChange{now: v.b, added: added, files: v.files}
	if v.row != nil && v.cur != nil {
		change.was = &v.cur.b
	}
	if w.Rounds, err = change.rows(txRounds{tx: tx, s: v.s, id: v.id, name: v.b.Name}); err != nil {
		return err
	}
	if err := tx.BindingSave(w); err != nil {
		return fmt.Errorf("save binding %q: %w", v.b.Name, err)
	}
	return nil
}

// placeIn says which repository and which session the binding is of. The repository is
// looked up when the binding is new or names another one than it did: a binding that
// keeps its own stays with the project even where that was renamed since.
func (v *bindingSave) placeIn(tx *db.Tx, w *db.BindingWrite) error {
	w.Session = sessionOf(v.b)
	url, dir := RepositoryOf(v.b)
	if url == "" && dir == "" {
		return nil
	}
	if v.cur != nil && v.cur.row.Project != "" {
		if wasURL, wasDir := RepositoryOf(v.cur.b); wasURL == url && wasDir == dir {
			return nil
		}
	}
	p, err := tx.ProjectSeen(url, dir, v.b.CreatedAt)
	if err != nil {
		return err
	}
	w.Binding.Project, w.Binding.ProjectURL = p.ID, p.OriginURL
	return nil
}

// sessionOf returns the harness session b answers to, nil when it names none. Every write
// of a binding's row passes it: without it the row and all its rounds get the id the
// binding was made with, which is not the session's once that was registered anew.
func sessionOf(b Binding) *db.Session {
	if b.MasterMind.Kind == "" || b.MasterMind.SessionID == "" {
		return nil
	}
	return &db.Session{ID: b.MasterMindID, HarnessKind: b.MasterMind.Kind, SessionID: b.MasterMind.SessionID}
}

// RepositoryOf returns the remote URL and the git common directory of b's repository.
// A served binding knows only the bare repository it is kept in.
func RepositoryOf(b Binding) (url, dir string) {
	switch {
	case b.RepoRef != nil:
		return b.RepoRef.OriginURL, b.RepoRef.CommonDir
	case b.Serve != nil:
		return "", b.Serve.BareRepo
	}
	return "", ""
}

// encode numbers the entries after the newest stored one.
func (v *bindingSave) encode(tx *db.Tx) ([]LogEntry, []db.Event, error) {
	if len(v.entries) == 0 {
		return nil, nil, nil
	}
	n, err := tx.EventMaxSeq(v.id)
	if err != nil {
		return nil, nil, err
	}
	added := make([]LogEntry, 0, len(v.entries))
	events := make([]db.Event, 0, len(v.entries))
	for _, e := range v.entries {
		if n >= v.s.maxLog() {
			return nil, nil, fmt.Errorf("log exceeds %d entries", v.s.maxLog())
		}
		n++
		e.Seq = n
		if e.TS.IsZero() {
			e.TS = time.Now().UTC()
		}
		ev, err := eventOf(e)
		if err != nil {
			return nil, nil, err
		}
		added, events = append(added, e), append(events, ev)
	}
	return added, events, nil
}

// txRounds reads what the rows of a binding's rounds are computed from inside the
// transaction that writes them.
type txRounds struct {
	tx       *db.Tx
	s        *Store
	id, name string
}

func (r txRounds) entriesOf(rounds []int) ([]LogEntry, error) {
	events, err := r.tx.EventsFor(r.id, rounds, string(KindPick), string(KindSwitch))
	if err != nil {
		return nil, err
	}
	return logEntriesOf(events)
}

func (r txRounds) storedRounds() ([]int, error) { return r.tx.RoundNumbers(r.id) }

// hasDone looks for the marker where the runner leaves it and among the saved files.
func (r txRounds) hasDone(round int) (bool, error) {
	if _, ok, err := r.s.statDisk(r.name, r.s.DonePath(r.name, round)); err == nil && ok {
		return true, nil
	}
	_, ok, err := r.tx.RoundFileGet(r.id, doneName(round))
	return ok, err
}

func (r txRounds) merged(round int) (*db.Round, error) {
	files, err := r.tx.RoundFilesOf(r.id, round)
	if err != nil || !slices.ContainsFunc(files, func(f db.RoundFile) bool { return isManifest(f.Name, round) }) {
		return nil, err
	}
	return rowOfRound(r.tx, r.id, round)
}

// saveFiles commits the rows of files that were saved already, with the rows of their
// rounds.
func (t *Tx) saveFiles(d *db.DB, cur *stored, files []db.RoundFile, pass bool) error {
	if len(files) == 0 {
		return nil
	}
	save := bindingSave{s: t.s, id: cur.row.ID, cur: cur, b: cur.b, files: files, pass: pass}
	return t.commitSave(d, &save)
}

// clearLeftover finishes the removal of a binding that had this name before, when a
// process died after the row was written and before the directory was gone: a new
// binding would take the old one's files for its own. Every round file in it was saved
// before the row was. A directory that was written to after the removal is of somebody
// who prepares the new binding, and stays.
func (s *Store) clearLeftover(d *db.DB, name string) error {
	info, err := os.Lstat(s.Dir(name))
	if err != nil || !info.IsDir() {
		return nil // no directory, or one that ensureBindingDir refuses
	}
	old, ok, err := d.RemovedBinding(s.owner, name)
	if err != nil || !ok {
		return err
	}
	if info.ModTime().After(old.RemovedAt.Add(time.Millisecond)) {
		return nil
	}
	_ = d.LiveDelete(old.ID) // read by nobody, and perhaps gone already
	return s.dropDir(name)
}

// assertCWDFree refuses a second active writer on the same working tree.
//
// A remote binding is exempt on both sides: its CWD is never a working tree a
// builder writes in, so it may share a CWD with any number of remote bindings.
// Readers are exempt too: a reader leaves artifacts and never changes the
// tree, so it never blocks a writer and is never blocked by one.
//
// Members of one chain share the chain's single tree by design: the writer b,
// its already-stored siblings (found through chain_member) and the siblings a
// create is writing beside it (passed in) are all exempt. Every other writer
// on the tree is still refused, which is the point of the exemption.
func (s *Store) assertCWDFree(b Binding, siblings []string) error {
	if b.Builder.Remote() || !isWriter(b) {
		return nil
	}
	stored, err := s.chainMemberNames(b.Name)
	if err != nil {
		return err
	}
	exempt := append(append([]string{b.Name}, siblings...), stored...)
	bindings, err := s.list()
	if err != nil {
		return err
	}
	for _, other := range bindings {
		if other.Builder.Remote() || !isWriter(other) {
			continue
		}
		if other.CWD == b.CWD && !slices.Contains(exempt, other.Name) && other.State != StateDone {
			return fmt.Errorf("%s is driven by binding %q (builder %s, round %d): %w",
				b.CWD, other.Name, other.BuilderCandidate, other.Round, ErrCWDTaken)
		}
	}
	return nil
}

// chainMemberNames returns the names of every binding of the chain that names
// name, in no particular order. A binding that is in no chain returns none, so
// a lone writer is exempt only from itself.
func (s *Store) chainMemberNames(name string) ([]string, error) {
	c, err := s.chainByMember(name)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return nil, err
	}
	rows, err := d.ChainMembers(c.ID)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.Binding)
	}
	return names, nil
}

// isWriter reports whether b's actor changes its tree. An empty shape is a
// writer: a record with no shape key reads as one.
func isWriter(b Binding) bool {
	return b.Shape != ShapeReader
}
