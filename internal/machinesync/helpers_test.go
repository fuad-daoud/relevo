package machinesync

import (
	"crypto/ed25519"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/keys"
)

var startedAt = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)

// machine is one machine with its stores, all of them in this process. There is no network:
// what one has is handed to another by deliver.
type machine struct {
	t     testing.TB
	name  string
	now   time.Time
	dir   string
	db    *db.DB
	files *filestore.Store
	cfg   *config.Store
	// labels is whether bind leaves a binding the labels it has, as the store does.
	labels bool
}

func (m *machine) SyncNotes() (db.SyncNotes, error) { return m.db.SyncNotes() }

func (m *machine) NoteSync(change func(*db.SyncNotes)) error { return m.db.NoteSync(change) }

func (m *machine) Peers() ([]db.Peer, error) { return m.db.Peers() }

func (m *machine) PeerSynced(machine string, s db.PeerSync, heads []changes.Head) error {
	return m.db.PeerSynced(machine, s, heads)
}

func (m *machine) deps() Deps {
	return Deps{DB: m.db, Peers: m, Files: m.files, Config: m.cfg, Now: func() time.Time { return m.now }}
}

// compares is Compare with another machine, whose answers come from its own store.
func (m *machine) compares(peer *machine) (stopped, news []string, err error) {
	m.t.Helper()
	d := m.deps()
	d.Peer = peer.id()
	return Compare(d, peer.heads(), peer.db.EntryHash)
}

// newMachine is a machine called name, whose id sorts as its name does.
func newMachine(t testing.TB, name string) *machine {
	t.Helper()
	return beganAt(t, name, startedAt)
}

// beganAt is a new machine whose list begins at a time.
func beganAt(t testing.TB, name string, now time.Time) *machine {
	t.Helper()
	m := &machine{t: t, name: name, now: now, dir: filepath.Join(t.TempDir(), "stores")}
	m.open()
	return m
}

// machineAt is a machine on a folder that may have its stores already.
func machineAt(t testing.TB, name, dir string) *machine {
	t.Helper()
	m := &machine{t: t, name: name, now: startedAt, dir: dir}
	m.open()
	return m
}

func (m *machine) close() {
	m.t.Helper()
	m.must(m.db.Close())
}

func (m *machine) id() string { return "01" + strings.ToUpper(m.name) }

func (m *machine) open() {
	m.t.Helper()
	d, err := db.Open(m.dir, db.Options{Machine: m.id(), Label: m.name})
	m.must(err)
	m.db = d
	m.t.Cleanup(func() { _ = d.Close() })
	m.files, err = filestore.Open(db.FilesDir(m.dir))
	m.must(err)
	m.cfg = config.Open(d)
	if _, err = changes.Open(d, m.now); !errors.Is(err, db.ErrKeyLost) {
		m.must(err)
	}
}

func (m *machine) must(err error) {
	m.t.Helper()
	if err != nil {
		m.t.Fatalf("%s: %v", m.name, err)
	}
}

func (m *machine) write(fn func(*db.Tx) error) {
	m.t.Helper()
	m.must(m.db.Tx(fn))
}

// key is what this machine signs with.
func (m *machine) key() ed25519.PrivateKey {
	m.t.Helper()
	raw, _, err := m.db.SecretGet(config.SecretClientKey)
	m.must(err)
	pair, err := keys.ParsePrivate(raw)
	m.must(err)
	return pair.Private
}

// own is this machine's list.
func (m *machine) own() changes.Head {
	m.t.Helper()
	heads := m.heads()
	i := slices.IndexFunc(heads, func(h changes.Head) bool { return h.Machine == m.id() })
	if i < 0 {
		m.t.Fatalf("%s has no list of its own", m.name)
	}
	return heads[i]
}

// says adds an entry to this machine's list and does what it says here, also where nobody could
// have it say that by a command.
func (m *machine) says(about string, v entry.Machine) {
	m.t.Helper()
	m.write(func(t *db.Tx) error {
		e, err := changes.Append(t, m.now, entry.KindMachine, about, v, nil)
		if err != nil {
			return err
		}
		return t.MachineArrive(m.id(), m.own().PublicKey, e, v)
	})
}

// knows is what this machine has of another one that it is paired with.
func (m *machine) knows(other *machine) {
	m.t.Helper()
	m.write(func(t *db.Tx) error { return t.MachinePair(m.now, other.id(), other.name, other.own().PublicKey) })
}

// pair makes two machines know each other's key.
func pair(a, b *machine) {
	a.knows(b)
	b.knows(a)
}

// removes takes another machine out here.
func (m *machine) removes(id string) {
	m.t.Helper()
	m.write(func(t *db.Tx) error { return t.MachineUnpair(m.now, id) })
}

func newPair(t testing.TB) (a, b *machine) {
	a, b = newMachine(t, "laptop"), newMachine(t, "zen")
	pair(a, b)
	return a, b
}

// give puts the contents of a file here that another machine has.
func (m *machine) give(from *machine, hash string) {
	m.t.Helper()
	r, err := from.files.Open(hash)
	m.must(err)
	defer func() { _ = r.Close() }() // it was only read
	_, _, err = m.files.Put(r)
	m.must(err)
}

// receive is Receive with the files fetched from the machine that has the entry.
func (m *machine) receive(from *machine, e changes.Entry) Outcome {
	m.t.Helper()
	for {
		out, err := Receive(m.deps(), e)
		m.must(err)
		if out.State != NeedsFiles {
			return out
		}
		for _, hash := range out.Files {
			m.give(from, hash)
		}
	}
}

func (m *machine) entries(list string, after int64) []changes.Entry {
	m.t.Helper()
	out, err := changes.Read(m.db, list, after, 1<<30)
	m.must(err)
	return out
}

func (m *machine) heads() []changes.Head {
	m.t.Helper()
	out, err := changes.Heads(m.db)
	m.must(err)
	return out
}

// deliver gives to everything that from has and to does not, and returns how many entries
// were taken. A list whose machine is not known yet waits for the next time.
func deliver(from, to *machine, stopped ...string) (taken int) {
	to.t.Helper()
	for _, h := range from.heads() {
		if slices.Contains(stopped, h.List) {
			continue
		}
		has, _, err := to.db.ListOf(h.List)
		to.must(err)
		for _, e := range from.entries(h.List, has.Number) {
			out := to.receive(from, e)
			if out.State == Refused || out.State == Gap {
				break
			}
			taken++
		}
	}
	return taken
}

// meet is the look at the lists that an exchange begins with, as each of the two makes it.
func meet(a, b *machine) (stopped []string, err error) {
	a.t.Helper()
	ofA, _, errA := a.compares(b)
	ofB, _, errB := b.compares(a)
	if err := errors.Join(errA, errB); err != nil {
		return nil, err
	}
	if !slices.Equal(ofA, ofB) {
		a.t.Fatalf("%s stops the lists %v and %s stops %v", a.name, ofA, b.name, ofB)
	}
	return ofA, nil
}

// exchange lets two machines have everything the other has, with the look for conflicts that
// ends an exchange.
func exchange(a, b *machine) {
	a.t.Helper()
	stopped, err := meet(a, b)
	a.must(err)
	for deliver(a, b, stopped...)+deliver(b, a, stopped...) > 0 {
	}
	for _, m := range []*machine{a, b} {
		m.must(Settle(m.deps()))
	}
}

// copyOf is the machine again, on a copy of its stores as they are now.
func (m *machine) copyOf() *machine {
	m.t.Helper()
	m.close()
	dir := filepath.Join(m.t.TempDir(), "stores")
	m.must(os.CopyFS(dir, os.DirFS(m.dir)))
	m.open()
	c := machineAt(m.t, m.name, dir)
	c.now, c.labels = m.now, m.labels
	return c
}

// everything is each row of each table that travels, and each file: what an old copy must leave
// as it is on both sides. It has more than dbtest.SharedRows, the lists themselves too.
func (m *machine) everything() (out []string) {
	m.t.Helper()
	raw, err := db.OpenRaw(db.SharedPath(m.dir))
	m.must(err)
	defer func() { _ = raw.Close() }() // it was only read
	tables := m.rows(raw, `SELECT name FROM sqlite_schema WHERE type = 'table'`)
	for _, table := range tables {
		table = strings.Trim(table, "[]")
		for _, row := range m.rows(raw, `SELECT * FROM "`+table+`"`) {
			out = append(out, table+" "+row)
		}
	}
	return append(out, m.saved()...)
}

func (m *machine) rows(raw *sql.DB, query string) (out []string) {
	m.t.Helper()
	rows, err := raw.Query(query)
	m.must(err)
	defer func() { _ = rows.Close() }() // what it read is checked below
	columns, err := rows.Columns()
	m.must(err)
	for rows.Next() {
		values, targets := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		m.must(rows.Scan(targets...))
		out = append(out, fmt.Sprint(values))
	}
	m.must(rows.Err())
	return out
}

// equal fails unless every machine has the same rows and the same files.
func equal(machines ...*machine) {
	t := machines[0].t
	t.Helper()
	want := dbtest.SharedRows(t, machines[0].db)
	for _, m := range machines[1:] {
		got := dbtest.SharedRows(t, m.db)
		if diff := difference(machines[0].name, want, m.name, got); diff != "" {
			t.Fatalf("the rows differ:\n%s", diff)
		}
		if a, b := machines[0].saved(), m.saved(); !slices.Equal(a, b) {
			t.Fatalf("%s has the files %v and %s %v", machines[0].name, a, m.name, b)
		}
	}
	for _, m := range machines {
		if wrong := dbtest.Miscopied(t, m.db); len(wrong) > 0 {
			t.Fatalf("%s has other rows than it was told of:\n%s", m.name, strings.Join(wrong, "\n"))
		}
	}
}

func difference(a string, as []string, b string, bs []string) string {
	var out []string
	for _, row := range as {
		if !slices.Contains(bs, row) {
			out = append(out, "only "+a+": "+row)
		}
	}
	for _, row := range bs {
		if !slices.Contains(as, row) {
			out = append(out, "only "+b+": "+row)
		}
	}
	return strings.Join(out, "\n")
}

// saved is the files this machine has, by their hash.
func (m *machine) saved() (out []string) {
	m.t.Helper()
	m.must(m.files.Walk(func(hash string, _ int64) error { out = append(out, hash); return nil }))
	slices.Sort(out)
	return out
}

func (m *machine) put(contents string) db.RoundFile {
	m.t.Helper()
	hash, size, err := m.files.Put(strings.NewReader(contents))
	m.must(err)
	return db.RoundFile{Hash: hash, Bytes: size, MTime: m.now}
}

// set edits one section of the settings as `relevo config set` does.
func (m *machine) set(sec config.Section, body string) {
	m.t.Helper()
	_, err := m.cfg.WithClock(func() time.Time { return m.now }).As("config set", "").Put(sec, []byte(body))
	m.must(err)
}

func (m *machine) body(sec config.Section) string {
	m.t.Helper()
	body, _, err := m.cfg.Body(sec)
	m.must(err)
	return string(body)
}

// bind saves a binding on its round n.
func (m *machine) bind(id, name string, n int, change func(*db.BindingWrite)) {
	m.t.Helper()
	w := db.BindingWrite{Binding: db.Binding{
		ID: id, Name: name, State: "active", Round: n, Doc: fmt.Sprintf(`{"name":%q}`, name), CreatedAt: startedAt, UpdatedAt: m.now,
	}}
	if m.labels {
		row, _, err := m.db.BindingByID(id)
		m.must(err)
		w.Binding.Project, w.Binding.ProjectURL, w.Binding.Feature, w.Binding.Ticket = row.Project, row.ProjectURL, row.Feature, row.Ticket
	}
	if change != nil {
		change(&w)
	}
	m.write(func(t *db.Tx) error {
		// One row of numbers for all rounds of a binding, as the store gives them.
		last, err := t.EventMaxSeq(id)
		for i, e := range w.Events {
			w.Events[i] = numbered(e, last+1+i, m.now)
		}
		return errors.Join(err, t.BindingSave(w))
	})
}

func numbered(e db.Event, seq int, at time.Time) db.Event {
	e.Seq, e.TS = seq, at
	e.Entry = fmt.Sprintf(`{"seq":%d,"ts":%q,"round":%d,"direction":%q,"kind":%q}`, seq, at.UTC().Format(time.RFC3339Nano), e.Round, e.Direction, e.Kind)
	return e
}

// sent is round n of a binding with its prompt in the log.
func sent(n int) func(*db.BindingWrite) {
	return func(w *db.BindingWrite) {
		w.Rounds = []db.Round{{Number: n, StartedAt: startedAt, Outcome: "open"}}
		w.Events = []db.Event{logged(n, "prompt")}
	}
}

// logged is an event that bind gives a number and a time.
func logged(round int, kind string) db.Event {
	return db.Event{Round: round, Direction: "to_runner", Kind: kind}
}

// closes is round n closed with a report, and the binding on the next one.
func (m *machine) closes(id, name string, n int, report string) {
	m.t.Helper()
	f := m.put(report)
	f.Name, f.Round = fmt.Sprintf("%03d-report.md", n), n
	m.bind(id, name, n+1, func(w *db.BindingWrite) {
		w.Rounds = []db.Round{{Number: n, StartedAt: startedAt, ClosedAt: &startedAt, Outcome: "reported"}}
		w.Events = []db.Event{logged(n, "report")}
		w.Files = []db.RoundFile{f}
	})
}

// finishes ends a binding on round n. Until then its rows may be ahead of what was told.
func (m *machine) finishes(id string, n int) {
	m.t.Helper()
	m.bind(id, id, n, func(w *db.BindingWrite) { w.Binding.State = "done" })
}
