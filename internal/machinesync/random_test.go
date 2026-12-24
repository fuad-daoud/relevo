package machinesync

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/hlc"
	"github.com/fuad-daoud/relevo/internal/keys"
)

var (
	seeds = flag.Int("seeds", 3, "how many random runs the convergence tests make, 200 in CI")
	seed  = flag.Uint64("seed", 0, "the one random run to make, 0 for all of them")
)

// Changes made by one run, over all its machines.
const randomChanges = 500

// world is some machines that change things at random, and meet at random.
type world struct {
	t        *testing.T
	rnd      *rand.Rand
	machines []*actor
	// links are the machines that can meet.
	links [][2]int
	made  int
	// restoring is whether machines are copied and restored at random too, from copies.
	restoring bool
	copies    []actor
	// goes is the place of the machine that is removed once so many changes were made, below zero
	// for none. It goes on by itself then, out is its id, and outAt the last number of its list on
	// the machine that removed it first.
	goes, goesAt int
	out          string
	outAt        int64
}

// actor is a machine with what it has under way.
type actor struct {
	*machine
	w        *world
	next     int
	bindings []*job
	chains   []*job
	// old is whether it found out that its data is an old copy, and stops the lists that it told
	// of, each with the id of the peer before it.
	old   bool
	stops map[string]bool
}

// job is a binding or a chain that is not finished.
type job struct {
	id, name string
	round    int
	open     bool
}

// aside is the actor as it is now, on a copy of its stores.
func (a *actor) aside() actor {
	c := *a
	c.machine = a.copyOf()
	c.bindings, c.chains, c.stops = jobsOf(a.bindings), jobsOf(a.chains), maps.Clone(a.stops)
	return c
}

func jobsOf(list []*job) (out []*job) {
	for _, j := range list {
		c := *j
		out = append(out, &c)
	}
	return out
}

// copiesOrRestores copies the data of a machine, or puts a machine back to one of its copies. A
// copy can be used more than once. The machine often ends while rounds run, and it goes on with
// what was under way when it was copied; what it begins has new ids, as in a store.
func (w *world) copiesOrRestores() {
	i := w.rnd.IntN(len(w.machines))
	a := w.machines[i]
	copies := slices.DeleteFunc(slices.Clone(w.copies), func(c actor) bool { return c.name != a.name })
	if len(copies) == 0 || w.rnd.IntN(3) == 0 {
		w.copies = append(w.copies, a.aside())
		return
	}
	for _, b := range a.bindings {
		if !b.open && w.rnd.IntN(2) == 0 {
			a.sends(b)
		}
	}
	if w.rnd.IntN(2) == 0 {
		w.meet()
	}
	back := copies[w.rnd.IntN(len(copies))].aside()
	back.now, back.next = a.now, a.next
	a.close()
	w.machines[i] = &back
	for range w.rnd.IntN(2) * w.rnd.IntN(40) {
		back.changes()
	}
}

func newWorld(t *testing.T, seed uint64, names []string, links [][2]int) *world {
	w := &world{t: t, rnd: rand.New(rand.NewPCG(seed, 1)), links: links, goes: -1}
	for _, name := range names {
		// No two clocks agree, and no two lists begin at one time.
		now := startedAt.Add(time.Duration(w.rnd.Int64N(int64(6 * time.Hour))))
		a := &actor{machine: beganAt(t, name, now), w: w, stops: map[string]bool{}}
		a.labels = true
		w.machines = append(w.machines, a)
		if w.rnd.IntN(2) == 0 {
			a.livesAlone()
		}
	}
	for _, l := range links {
		pair(w.machines[l[0]].machine, w.machines[l[1]].machine)
	}
	return w
}

// livesAlone works before the first pairing, and has its key replaced at times, by whichever of
// the ways or half way: then the pairing, which looks first, finds a list with the key before.
func (a *actor) livesAlone() {
	for range 1 + a.w.rnd.IntN(3) {
		for range a.w.rnd.IntN(30) {
			a.changes()
		}
		if a.w.rnd.IntN(3) > 0 {
			a.must(a.takesKey())
			continue
		}
		made, err := keys.Generate()
		a.must(err)
		raw, err := keys.MarshalPrivate(made)
		a.must(err)
		a.must(db.SecretStore{DB: a.db}.SecretPut(config.SecretClientKey, raw, a.now))
	}
	_, err := changes.Open(a.db, a.now)
	a.must(err)
	if public, _ := a.key().Public().(ed25519.PublicKey); a.own().PublicKey != keys.MarshalPublic(public, "") {
		a.t.Fatalf("%s has another key than its list", a.name)
	}
}

// removesOne has one of three machines taken out by any other one that knows it. None of the
// others may be cut off by it.
func (w *world) removesOne() {
	gone := w.machines[w.goes]
	w.goes, w.out = -1, gone.id()
	by := slices.DeleteFunc(slices.Clone(w.machines), func(a *actor) bool {
		_, knows, err := a.db.KnownMachine(gone.id())
		a.must(err)
		return a == gone || !knows
	})
	first := by[w.rnd.IntN(len(by))]
	has, _, err := first.db.ListOf(gone.own().List)
	first.must(err)
	w.outAt = has.Number
	first.removes(gone.id())
	w.links = slices.DeleteFunc(slices.Clone(w.links), func(l [2]int) bool { return w.machines[l[0]] == gone || w.machines[l[1]] == gone })
}

// removeToo has every machine that is told that it holds more of the removed one take it out as
// well, as the owner does who wants the others to have that.
func (w *world) removeToo() (any bool) {
	for _, a := range w.in() {
		cut, err := a.db.MachinesCutOff()
		a.must(err)
		for _, m := range cut {
			a.removes(m.ID)
			any = true
		}
	}
	return any
}

// in is the machines that nobody took out.
func (w *world) in() []*actor {
	return slices.DeleteFunc(slices.Clone(w.machines), func(a *actor) bool { return a.id() == w.out })
}

// run makes the changes with meetings in between that may end anywhere, then finishes what
// is under way and lets everybody have everything.
func (w *world) run() {
	w.runTo(randomChanges)
	for _, a := range w.machines {
		a.finishAll()
	}
	w.allMeet()
	if w.removeToo() {
		w.allMeet()
	}
}

func (w *world) allMeet() {
	for range len(w.links) + 1 {
		for _, l := range w.links {
			a, b := w.machines[l[0]], w.machines[l[1]]
			stopped, ok := w.begins(a, b)
			if !ok {
				continue
			}
			for deliver(a.machine, b.machine, stopped...)+deliver(b.machine, a.machine, stopped...) > 0 {
			}
			a.must(Settle(a.deps()))
			b.must(Settle(b.deps()))
		}
	}
}

func (w *world) runTo(changes int) {
	for w.made < changes {
		a := w.machines[w.rnd.IntN(len(w.machines))]
		a.now = a.now.Add(time.Duration(w.rnd.Int64N(int64(10 * time.Minute))))
		if w.rnd.IntN(12) == 0 {
			w.meet()
			continue
		}
		if w.restoring && w.rnd.IntN(60) == 0 {
			w.copiesOrRestores()
			continue
		}
		a.changes()
		if w.made++; w.goes >= 0 && w.made >= w.goesAt {
			w.removesOne()
		}
	}
}

// meet lets a machine take from another one until the connection goes away, which can be in
// the middle of a list or of a file.
func (w *world) meet() {
	l := w.links[w.rnd.IntN(len(w.links))]
	from, to := w.machines[l[0]], w.machines[l[1]]
	stopped, ok := w.begins(from, to)
	if !ok {
		return
	}
	if w.rnd.IntN(2) == 0 {
		from, to = to, from
	}
	left := w.rnd.IntN(120)
	heads := from.heads()
	w.rnd.Shuffle(len(heads), func(i, j int) { heads[i], heads[j] = heads[j], heads[i] })
	for _, h := range heads {
		if slices.Contains(stopped, h.List) {
			continue
		}
		has, _, err := to.db.ListOf(h.List)
		to.must(err)
		for _, e := range from.entries(h.List, has.Number) {
			if left--; left < 0 || !to.takes(from.machine, e) {
				break
			}
		}
	}
	if w.rnd.IntN(3) == 0 {
		to.must(Settle(to.deps()))
	}
	// Also in the middle a copy is what the last entry of it says.
	if wrong := dbtest.Miscopied(to.t, to.db); len(wrong) > 0 {
		w.t.Fatalf("%s has other rows than it was told of:\n%s", to.name, strings.Join(wrong, "\n"))
	}
	if w.rnd.IntN(10) == 0 {
		to.close()
		to.open()
		to.must(Resume(to.deps()))
	}
}

// begins compares the lists of two machines, each side by itself, and reports whether an exchange
// may follow and without which lists. What it must find is read off every entry that the two
// have, and it changes no row and no file.
func (w *world) begins(a, b *actor) (stopped []string, ok bool) {
	w.t.Helper()
	sides := []*actor{a, b}
	var before [2][]string
	if w.restoring {
		before = [2][]string{a.everything(), b.everything()}
	}
	lacks := []bool{a.lacksOf(b), b.lacksOf(a)}
	want := parted(a.machine, b.machine)
	ok = true
	for i, m := range sides {
		peer := sides[1-i]
		stops, news, err := m.compares(peer.machine)
		if m.old = m.old || lacks[i]; m.old || lacks[1-i] {
			if ok = false; !errors.Is(err, ErrOldCopy) {
				w.t.Fatalf("%s compares with %s: %v, want ErrOldCopy", m.name, peer.name, err)
			}
			continue
		}
		if m.must(err); !slices.Equal(stops, want) {
			w.t.Fatalf("%s stops the lists %v with %s, want %v", m.name, stops, peer.name, want)
		}
		untold := 0
		for _, list := range want {
			if key := peer.id() + " " + list; !m.stops[key] {
				m.stops[key] = true
				untold++
			}
		}
		if len(news) != untold {
			w.t.Fatalf("%s tells of %q, want %d of the lists %v", m.name, news, untold, want)
		}
	}
	for i, m := range sides {
		if m.oldCopy() != m.old {
			w.t.Fatalf("%s remembers an old copy: %v, want %v", m.name, m.oldCopy(), m.old)
		}
		if w.restoring {
			if diff := difference("before", before[i], "after", m.everything()); diff != "" {
				w.t.Fatalf("the comparison changed %s:\n%s", m.name, diff)
			}
		}
	}
	return want, ok
}

// lacksOf reports whether a peer has an entry of this machine that is not here.
func (a *actor) lacksOf(peer *actor) bool {
	mine := a.hashes()
	for list, hashes := range peer.hashes() {
		for n, h := range hashes {
			if h.machine == a.id() && mine[list][n] != h {
				return true
			}
		}
	}
	return false
}

type madeHash struct{ machine, hash string }

// hashes is every entry that a machine has, by its list and number.
func (m *machine) hashes() map[string]map[int64]madeHash {
	m.t.Helper()
	raw, err := db.OpenRaw(db.SharedPath(m.dir))
	m.must(err)
	defer func() { _ = raw.Close() }() // it was only read
	rows, err := raw.Query(`SELECT l.id, l.machine, e.number, hex(e.hash) FROM list l JOIN entry e ON e.list = l.id`)
	m.must(err)
	defer func() { _ = rows.Close() }() // what it read is checked below
	out := map[string]map[int64]madeHash{}
	for rows.Next() {
		var list string
		var n int64
		var h madeHash
		m.must(rows.Scan(&list, &h.machine, &n, &h.hash))
		if out[list] == nil {
			out[list] = map[int64]madeHash{}
		}
		out[list][n] = h
	}
	m.must(rows.Err())
	return out
}

// parted returns the lists of which two machines have another entry under one number.
func parted(a, b *machine) (lists []string) {
	theirs := b.hashes()
	for list, hashes := range a.hashes() {
		for n, h := range hashes {
			if o, both := theirs[list][n]; both && o != h {
				lists = append(lists, list)
				break
			}
		}
	}
	slices.Sort(lists)
	return lists
}

// takes receives one entry, and reports false when its list or the connection ends here.
func (a *actor) takes(from *machine, e changes.Entry) bool {
	out, err := Receive(a.deps(), e)
	a.must(err)
	for _, hash := range out.Files {
		if !a.fetches(from, hash) {
			return false
		}
	}
	if out.State == NeedsFiles {
		out, err = Receive(a.deps(), e)
		a.must(err)
	}
	switch out.State {
	case Applied, Had:
		return true
	case Refused:
		return false // its machine is not known yet
	default:
		a.t.Fatalf("%s: %s %s is %+v", a.name, e.Kind, e.Key, out)
		return false
	}
}

// fetches goes on with a file where the last connection left it.
func (a *actor) fetches(from *machine, hash string) bool {
	r, err := from.files.Open(hash)
	a.must(err)
	defer func() { _ = r.Close() }() // it was only read
	contents, err := io.ReadAll(r)
	a.must(err)
	p, err := a.files.Partial(hash, int64(len(contents)))
	a.must(err)
	rest := contents[p.Offset():]
	if a.w.rnd.IntN(8) == 0 {
		_, err = p.Write(rest[:a.w.rnd.IntN(len(rest)+1)])
		a.must(errors.Join(err, p.Close()))
		return false
	}
	_, err = p.Write(rest)
	a.must(errors.Join(err, p.Finish()))
	return true
}

// changes makes one change of any kind.
func (a *actor) changes() {
	switch a.w.rnd.IntN(10) {
	case 0, 1:
		a.edits()
	case 2:
		a.limits()
	case 3:
		a.projects()
	case 4:
		a.chain()
	case 5:
		a.renames()
	default:
		a.works()
	}
}

func (a *actor) pick(of ...string) string { return of[a.w.rnd.IntN(len(of))] }

// edits changes, adds, moves or removes items of one section.
func (a *actor) edits() {
	cfg := a.cfg.WithClock(func() time.Time { return a.now }).As("config set", "")
	sec := config.Section(a.pick("servers", "candidates", "accounts", "agents", "actors", "policy"))
	var err error
	switch a.w.rnd.IntN(12) {
	case 0:
		err = cfg.Delete(sec)
	case 1:
		err = a.restores(cfg)
	default:
		_, err = cfg.Put(sec, a.section(sec))
	}
	// A random document may name something that is not there. That is refused, and is what it
	// was.
	if err != nil && !errors.Is(err, config.ErrInvalidValue) && !errors.Is(err, config.ErrNoChange) {
		a.must(err)
	}
}

func (a *actor) restores(cfg *config.Store) error {
	log, err := cfg.Log(0)
	a.must(err)
	if len(log) == 0 {
		return nil
	}
	return cfg.Restore(a.pick("servers/s1", "candidates/c1", "order/candidates", "agents/x1", "actors/a1", "policy"), log[a.w.rnd.IntN(len(log))].Rev)
}

func (a *actor) section(sec config.Section) []byte {
	if sec == config.Policy {
		return fmt.Appendf(nil, `{"max_switches":%d}`, 1+a.w.rnd.IntN(5))
	}
	item := map[config.Section]func(n int) string{
		config.Servers: func(int) string {
			return fmt.Sprintf(`{"url":"https://zen:%d","fingerprint":"sha256:abcd"}`, 1000+a.w.rnd.IntN(9000))
		},
		config.Candidates: func(n int) string {
			return fmt.Sprintf(`{"name":"c%d","harness":"claude","provider":"anthropic","model":"m%d-%d","roles":["builder"]}`, n, n, a.w.rnd.IntN(3))
		},
		config.Accounts: func(n int) string {
			return fmt.Sprintf(`{"name":"w%d","harness":"claude","groups":["%s"],"config_dir":"/%s/%d"}`, n, a.pick("anthropic", "openai"), a.name, n)
		},
		config.Agents: func(n int) string {
			return fmt.Sprintf(`{"shape":"%s","native":{"claude":{"agent":"x%d"}}}`, a.pick("writer", "reader"), n)
		},
		config.Actors: func(int) string {
			return fmt.Sprintf(`{"agent":"x%d","candidates":["c%d"]}`, 1+a.w.rnd.IntN(3), 1+a.w.rnd.IntN(3))
		},
	}[sec]
	array := sec == config.Candidates || sec == config.Accounts
	prefix := map[config.Section]string{config.Servers: "s", config.Agents: "x", config.Actors: "a"}[sec]
	var items []string
	for _, n := range a.w.rnd.Perm(3)[:1+a.w.rnd.IntN(3)] {
		if text := item(n + 1); array {
			items = append(items, text)
		} else {
			items = append(items, fmt.Sprintf(`"%s%d":%s`, prefix, n+1, text))
		}
	}
	if array {
		return []byte("[" + strings.Join(items, ",") + "]")
	}
	return []byte("{" + strings.Join(items, ",") + "}")
}

func (a *actor) limits() {
	a.write(func(t *db.Tx) error {
		stamp, err := hlc.Next(t.Clock(), a.now)
		if err != nil {
			return err
		}
		l := db.Limit{Subject: a.pick("anthropic", "openai"), Scope: a.pick("", "", a.name), Stamp: stamp, UpdatedAt: a.now}
		if a.w.rnd.IntN(3) > 0 {
			l.Value = fmt.Appendf(nil, `[{"kind":"usage","n":%d}]`, a.w.rnd.IntN(100))
		}
		_, err = t.LimitPut(l)
		return err
	})
}

// repository is one of a few, whose remote may be another one than it was: it was renamed, or
// renamed back, or it got its first one.
func (a *actor) repository() (url, dir string) {
	which := a.pick("one", "two", "three", "bare")
	dir = "/" + a.name + "/" + which
	if which == "bare" && a.w.rnd.IntN(4) > 0 {
		return "", dir
	}
	return "https://example.com/a/" + which + a.pick("", "", "", "-moved"), dir
}

// sees returns the project of a repository, which is where the work of a binding is.
func (a *actor) sees() (p db.Project) {
	url, dir := a.repository()
	a.write(func(t *db.Tx) (err error) {
		p, err = t.ProjectSeen(url, dir, a.now)
		return err
	})
	return p
}

func (a *actor) projects() {
	switch a.w.rnd.IntN(5) {
	case 0, 1:
		a.sees()
		return
	case 2:
		a.renamesRemote()
		return
	}
	url, dir := a.repository()
	repo := db.Repo{CommonDir: &dir}
	if url != "" {
		repo.OriginURL = &url
	}
	_, err := a.db.SetRepoConsent(repo, db.Consent(a.pick(string(db.ConsentYes), string(db.ConsentNo), string(db.ConsentUnset))), a.now)
	a.must(err)
}

// renamesRemote moves all of a repository to its other URL, as a person does by name.
func (a *actor) renamesRemote() {
	name := a.pick("one", "two", "three", "bare")
	from, to := "https://example.com/a/"+name, "https://example.com/a/"+name+"-moved"
	if a.w.rnd.IntN(2) == 0 {
		from, to = to, from
	}
	_, err := a.db.ProjectRename(db.ProjectRenameParams{FromURL: from, ToURL: to, FromOwnerRepo: "a/x", ToOwnerRepo: "a/y"})
	if !errors.Is(err, db.ErrNothingToRename) {
		a.must(err)
	}
}

func (a *actor) renames() {
	a.write(func(t *db.Tx) error { return t.InstallationTouch(a.id(), a.name+a.pick("", "-old", "-new"), a.now) })
}

// works takes one binding a step further, or begins one.
func (a *actor) works() {
	if len(a.bindings) < 2 || a.w.rnd.IntN(5) == 0 {
		a.next++
		b := &job{id: fmt.Sprintf("%s-b%d", a.name, a.next), name: a.freeName(a.bindings), round: 1}
		if b.name != "" {
			p := a.sees()
			a.bind(b.id, b.name, 1, func(w *db.BindingWrite) {
				a.labelled(w)
				w.Binding.Project, w.Binding.ProjectURL = p.ID, p.OriginURL
			})
			a.bindings = append(a.bindings, b)
		}
		return
	}
	i := a.w.rnd.IntN(len(a.bindings))
	b := a.bindings[i]
	switch roll := a.w.rnd.IntN(11); {
	case roll == 0:
		a.finish(b)
		a.bindings = slices.Delete(a.bindings, i, i+1)
	case roll == 10:
		a.bind(b.id, b.name, b.round, a.labelled)
	case !b.open:
		a.sends(b)
	case roll < 3:
		// The log grows, which is told with the end of the round.
		a.bind(b.id, b.name, b.round, func(w *db.BindingWrite) {
			w.Events = []db.Event{logged(b.round, "note")}
		})
	case roll < 5:
		why := a.pick("a question", "it is gone")
		a.bind(b.id, b.name, b.round, func(w *db.BindingWrite) {
			w.Binding.State = a.pick("active", "needs_you")
			w.Rounds = []db.Round{{Number: b.round, StartedAt: startedAt, Outcome: "open", NeedsOwner: &why}}
		})
	default:
		a.ends(b, fmt.Sprintf("report %d of %s", a.w.rnd.IntN(1e6), b.id))
	}
}

func (a *actor) sends(b *job) {
	a.bind(b.id, b.name, b.round, sent(b.round))
	b.open = true
}

// ends closes the round that a binding is on.
func (a *actor) ends(b *job, report string) {
	a.closes(b.id, b.name, b.round, report)
	b.round, b.open = b.round+1, false
}

func (a *actor) labelled(w *db.BindingWrite) {
	w.Binding.Feature, w.Binding.Ticket = a.pick("", "sync", "stores"), a.pick("", "#1")
}

// freeName is a name that no live job here has, "" when all are taken. Names come again, as
// people's do.
func (a *actor) freeName(live []*job) string {
	name := a.pick("webshop", "api", "site", "tools")
	if slices.ContainsFunc(live, func(j *job) bool { return j.name == name }) {
		return ""
	}
	return name
}

func (a *actor) finish(b *job) {
	if b.open {
		a.ends(b, "the last of "+b.id)
	}
	a.bind(b.id, b.name, b.round, func(w *db.BindingWrite) { w.Binding.State, w.Binding.FinishedAt = "done", &a.now })
	a.write(func(t *db.Tx) error { return t.BindingRemove(b.id, a.now) })
}

// chain takes one chain a step further, or begins one.
func (a *actor) chain() {
	if len(a.chains) == 0 || a.w.rnd.IntN(4) == 0 {
		a.next++
		c := &job{id: fmt.Sprintf("%s-c%d", a.name, a.next), name: a.freeName(a.chains)}
		if c.name != "" {
			a.chains = append(a.chains, c)
			a.puts(c, "running")
		}
		return
	}
	i := a.w.rnd.IntN(len(a.chains))
	c := a.chains[i]
	c.round++
	switch status := a.pick("running", "halted", "stopped", "done"); status {
	case "done":
		a.endsChain(c)
		a.chains = slices.Delete(a.chains, i, i+1)
	default:
		a.puts(c, status)
	}
}

func (a *actor) puts(c *job, status string) {
	a.write(func(t *db.Tx) error {
		return errors.Join(
			t.ChainPut(db.ChainRow{
				ID: c.id, Name: c.name, Status: status, Phase: "building", Step: fmt.Sprint("step ", c.round), Plan: 1, Plans: 2,
				Reason: a.pick("", "a limit"), CreatedAt: startedAt, UpdatedAt: a.now,
			}),
			t.ChainMembersPut(c.id, []db.ChainMemberRow{{ChainID: c.id, Binding: c.name + "-builder", Actor: "builder", Seq: 1}}),
			t.ChainEventAppend(c.id, db.ChainEventRow{TS: a.now, Phase: "building", Step: "x", Round: c.round, Plan: 1, Event: `{"n":1}`, Action: `{}`}),
			t.ChainCheckPut(db.ChainCheckRow{ChainID: c.id, Run: 1 + c.round%3, Step: "check", Command: "true", Result: a.pick("pass", "fail"), CreatedAt: startedAt}),
		)
	})
}

func (a *actor) endsChain(c *job) {
	a.puts(c, "done")
	a.write(func(t *db.Tx) error { return t.ChainDelete("", c.name) })
}

func (a *actor) finishAll() {
	for _, b := range a.bindings {
		a.finish(b)
	}
	for _, c := range a.chains {
		a.endsChain(c)
	}
	a.bindings, a.chains = nil, nil
}

func (w *world) equal() {
	w.t.Helper()
	in := w.in()
	all := make([]*machine, len(in))
	for i, a := range in {
		all[i] = a.machine
		if n := len(a.waiting()); n > 0 {
			w.t.Errorf("%d entries wait on %s", n, a.name)
		}
	}
	equal(all...)
}

// conflictsAreFair checks what every machine is told: that the edit it calls kept is newer,
// that the one it calls lost does not say what is in force, and that the history has it.
func (w *world) conflictsAreFair() {
	w.t.Helper()
	for _, a := range w.machines {
		a.conflicts()
		list, err := a.db.Conflicts()
		a.must(err)
		for _, c := range list {
			if !c.Kept.Newer(c.Lost) {
				w.t.Errorf("%s kept %+v of %s and lost the newer %+v", a.name, c.Kept, c.Key, c.Lost)
			}
		}
	}
}

// everyLossIsTold checks that no edit is gone in silence. It reads the edits off the lists: one
// that nobody built on, and whose value was not in force since it parted from what is, has to be
// on record on every machine that made an edit of its line or began the other one.
func (w *world) everyLossIsTold() {
	w.t.Helper()
	made, late := map[string]map[entry.Edit]entry.Setting{}, map[entry.Edit]bool{}
	a := w.in()[0]
	for _, h := range a.heads() {
		for _, e := range a.entries(h.List, 0) {
			if e.Kind != entry.KindSetting {
				continue
			}
			var v entry.Setting
			a.must(json.Unmarshal(e.Value, &v))
			if made[e.Key] == nil {
				made[e.Key] = map[entry.Edit]entry.Setting{}
			}
			id := entry.Edit{Stamp: v.Stamp, Machine: h.Machine}
			made[e.Key][id] = v
			late[id] = h.Machine == w.out && e.Number > w.outAt
		}
	}
	for key, edits := range made {
		w.lossesOf(key, edits)
	}
	w.onlyLossesAreTold(made, late)
}

// onlyLossesAreTold checks that no conflict is told that is none: whoever made the edit that it
// calls kept, or one that this was made over, knew the one that it calls lost or said the same.
//
// late are the edits that the removed machine made after what the first removal of it names. Where
// one of them is between the two, it came with the second removal if at all, and until then nobody
// could wait for it.
func (w *world) onlyLossesAreTold(made map[string]map[entry.Edit]entry.Setting, late map[entry.Edit]bool) {
	w.t.Helper()
	for _, m := range w.in() {
		for _, c := range m.told() {
			edits := made[c.Key]
			ours := since(edits, c.Kept, since(edits, c.Lost, nil)[1:])
			if slices.ContainsFunc(ours, func(id entry.Edit) bool { return late[id] }) {
				continue
			}
			for _, id := range ours {
				if v, ok := edits[id]; ok && sameValue(v.Value, edits[c.Lost].Value) {
					w.t.Errorf("%s was told that %+v of %s lost to %+v, which was made knowing it or %+v", m.name, c.Lost, c.Key, c.Kept, id)
				}
			}
		}
	}
}

// since is an edit and those before it, up to one of another line.
func since(edits map[entry.Edit]entry.Setting, id entry.Edit, other []entry.Edit) (line []entry.Edit) {
	for next := &id; next != nil && !slices.Contains(other, *next); next = edits[*next].Replaced {
		line = append(line, *next)
	}
	return line
}

func (w *world) lossesOf(key string, edits map[entry.Edit]entry.Setting) {
	w.t.Helper()
	var kept entry.Edit
	over := map[entry.Edit]bool{}
	for id, v := range edits {
		if id.Newer(kept) {
			kept = id
		}
		if v.Replaced != nil {
			over[*v.Replaced] = true
		}
	}
	for lost, v := range edits {
		if lost == kept || over[lost] {
			continue
		}
		ours := since(edits, kept, since(edits, lost, nil))
		if slices.ContainsFunc(ours, func(id entry.Edit) bool { return sameValue(edits[id].Value, v.Value) }) {
			continue
		}
		part := append(since(edits, lost, since(edits, kept, nil)), ours[len(ours)-1])
		for _, m := range w.in() {
			had := slices.ContainsFunc(part, func(e entry.Edit) bool { return e.Machine == m.id() })
			told := slices.ContainsFunc(m.told(), func(c db.Conflict) bool { return c.Key == key && c.Lost == lost })
			if had && !told {
				w.t.Errorf("%s was not told that the edit %+v of %s lost to %+v", m.name, lost, key, kept)
			}
		}
	}
}

// rowsAreTheLists gives everything that a machine has to a new one, list by list in any order. It
// has to come to the same rows: they follow from the entries, also of a list that others have in
// another version, and on an old copy.
func (w *world) rowsAreTheLists(from *actor) {
	w.t.Helper()
	m := newMachine(w.t, "attic")
	m.now = from.now
	lists := from.heads()
	for _, h := range lists {
		m.write(func(t *db.Tx) error { return t.MachinePair(m.now, h.Machine, h.Machine, h.PublicKey) })
	}
	w.rnd.Shuffle(len(lists), func(i, j int) { lists[i], lists[j] = lists[j], lists[i] })
	// Its own list tells of the machine whose lists the others are.
	for _, h := range append([]changes.Head{from.own()}, lists...) {
		has, _, err := m.db.ListOf(h.List)
		m.must(err)
		for _, e := range from.entries(h.List, has.Number) {
			if out := m.receive(from.machine, e); out.State == Refused || out.State == Gap {
				w.t.Fatalf("%s: entry %s/%d of %s = %+v", m.name, e.List, e.Number, from.name, out)
			}
		}
	}
	m.must(Settle(m.deps()))
	rows := slices.DeleteFunc(dbtest.SharedRows(w.t, m.db), func(r string) bool { return strings.Contains(r, m.id()) })
	if diff := difference(from.name, dbtest.SharedRows(w.t, from.db), m.name, rows); diff != "" {
		w.t.Errorf("the rows do not follow from the lists:\n%s", diff)
	}
	if wrong := dbtest.Miscopied(w.t, from.db); len(wrong) > 0 {
		w.t.Errorf("%s has other rows than it was told of:\n%s", from.name, strings.Join(wrong, "\n"))
	}
	m.close()
}

// theRestConverges checks every two machines whose data is no old copy: all lists are the same,
// but for one that they hold in two versions, and where all are the rows and files are too.
func (w *world) theRestConverges() {
	w.t.Helper()
	whole := true
	for _, l := range w.links {
		a, b := w.machines[l[0]], w.machines[l[1]]
		if a.old || b.old {
			whole = false
			continue
		}
		stopped := parted(a.machine, b.machine)
		same := func(x, y changes.Head) bool { return x == y || x.List == y.List && slices.Contains(stopped, x.List) }
		if x, y := a.heads(), b.heads(); !slices.EqualFunc(x, y, same) {
			w.t.Errorf("%s and %s stop %v and end with the lists %+v and %+v", a.name, b.name, stopped, x, y)
		}
		if len(stopped) > 0 {
			whole = false
			continue
		}
		equal(a.machine, b.machine)
	}
	if whole {
		w.equal()
		w.everyLossIsTold()
	}
}

func (m *machine) told() []db.Conflict {
	m.t.Helper()
	out, err := m.db.Conflicts()
	m.must(err)
	return out
}

// everySeed makes a run of each seed, or one in share of them.
func everySeed(t *testing.T, share int, run func(t *testing.T, seed uint64)) {
	from, to := uint64(1), uint64((*seeds+share-1)/share)
	if *seed != 0 {
		from, to = *seed, *seed
	}
	for s := from; s <= to; s++ {
		t.Run(fmt.Sprint("seed ", s), func(t *testing.T) {
			t.Parallel()
			t.Cleanup(func() {
				if t.Failed() {
					t.Logf("this is -run '^%s' -seed %d", strings.SplitN(t.Name(), "/", 2)[0], s)
				}
			})
			run(t, s)
		})
	}
}

// TestTwoMachinesConverge makes random changes of every kind on two machines, whose
// connection goes away at random, and then lets them have everything.
func TestTwoMachinesConverge(t *testing.T) {
	t.Parallel()
	everySeed(t, 1, func(t *testing.T, seed uint64) {
		w := newWorld(t, seed, []string{"laptop", "zen"}, [][2]int{{0, 1}})
		w.run()
		w.equal()
		w.conflictsAreFair()
		w.everyLossIsTold()
	})
}

// TestThreeMachinesConvergeThroughOne is the same where two of them never meet, and one of those
// may be removed on the way.
func TestThreeMachinesConvergeThroughOne(t *testing.T) {
	t.Parallel()
	everySeed(t, 1, func(t *testing.T, seed uint64) {
		w := newWorld(t, seed, []string{"laptop", "tower", "zen"}, [][2]int{{0, 1}, {1, 2}})
		if w.rnd.IntN(2) == 0 {
			// Not the one in the middle, without which the others never meet.
			w.goes, w.goesAt = 2*w.rnd.IntN(2), w.rnd.IntN(randomChanges)
		}
		w.run()
		w.equal()
		w.conflictsAreFair()
		w.everyLossIsTold()
	})
}

// TestARestoredMachineConverges is the same where machines are put back to copies of their data
// made during the run, any number of times, and go on from there before or after they meet
// another one. An old copy is found before anything is exchanged with it, and works on by itself,
// as does a machine that is removed. The others converge.
func TestARestoredMachineConverges(t *testing.T) {
	t.Parallel()
	everySeed(t, 1, func(t *testing.T, seed uint64) {
		names, links := []string{"laptop", "tower", "zen"}, [][2]int{{0, 1}, {1, 2}, {0, 2}}
		if seed%3 == 0 {
			names, links = names[:2], links[:1]
		}
		w := newWorld(t, seed, names, links)
		w.restoring = true
		if len(names) == 3 && w.rnd.IntN(2) == 0 {
			w.goes, w.goesAt = w.rnd.IntN(3), w.rnd.IntN(randomChanges)
		}
		w.run()
		w.theRestConverges()
		w.conflictsAreFair()
		for _, a := range w.machines {
			w.rowsAreTheLists(a)
		}
	})
}
