package convert

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/hlc"
	"github.com/fuad-daoud/relevo/internal/store"
)

// oldStamp is the newest edit of one key of a synced document, and who made it.
type oldStamp struct {
	stamp   hlc.Stamp
	machine string
}

// The documents v0.27.3 stamped the edits of. A key of the settings stands alone,
// and one of another document has the document's name before it.
const (
	configDoc  = "config"
	limitKeys  = "gates/"
	answerKeys = "consent/"
)

// readStamps joins what this machine stamped with what it took from others. The
// newer one is the edit that stands.
func (b *builder) readStamps(ctx context.Context) (map[string]oldStamp, error) {
	out := map[string]oldStamp{}
	newer := func(key string, s oldStamp) {
		if url, ok := strings.CutPrefix(key, answerKeys); ok {
			key = answerKeys + db.ProjectRemote(url)
		}
		if was, ok := out[key]; !ok || s.stamp > was.stamp || s.stamp == was.stamp && s.machine > was.machine {
			out[key] = s
		}
	}
	if _, err := b.old.each(ctx, "config_write_stamp", func(row oldRow) error {
		c := cellReader{row: row}
		newer(c.text("key"), oldStamp{hlc.Stamp(c.stamp("stamp")), b.old.self})
		return c.err
	}); err != nil {
		return nil, err
	}
	_, err := b.old.each(ctx, "shared_applied", func(row oldRow) error {
		c := cellReader{row: row}
		key := c.text("key")
		if doc := c.text("doc"); doc != configDoc {
			key = doc + "/" + key
		}
		newer(key, oldStamp{hlc.Stamp(c.stamp("stamp")), cmp.Or(c.text("origin"), b.old.self)})
		return c.err
	})
	for key, s := range out {
		s.machine = b.teller(s.machine)
		out[key] = s
	}
	return out, err
}

// teller is the machine that tells the others of what this one made. A server tells nobody,
// and a machine that is paired later would never hear of it, so this one does it in its
// place. Every machine does, and the same edit from two of them is one. A server is known by
// having no binding of its own.
func (b *builder) teller(machine string) string {
	if b.machines[machine] {
		return machine
	}
	return b.old.self
}

// project is a repository in the new store.
type project struct{ id, url string }

// projectAt is the project of a repository with this remote, or in this directory of a machine.
// The old version had a remote with a login for another repository than the one without.
func projectAt(machine, url, dir string) project {
	url = db.ProjectRemote(url)
	return project{db.ProjectID(machine, url, dir), url}
}

// projectRow is one that is still being merged from its old rows.
type projectRow struct {
	project
	// dir is set for one that is nothing but a directory of this machine.
	dir, label, firstSeen string
	answer
}

// answer is what a person said about a repository.
type answer struct {
	consent, at any
	machine     string
	// own says it is from a row of this machine, which stands before every other
	// machine's: it is the one the old version went by here.
	own bool
}

// dirClaim is a word on which repository a directory of this machine is of.
type dirClaim struct {
	project
	// row says it is an old row's word and not a record's.
	row  bool
	seen string
}

// outweighs decides between two words on one directory. A row stands before any record,
// because it has the answer a person gave for the directory. Of two records one with a
// remote does: a directory whose remote is gone is still the repository it was. Then the
// later word stands. The id only settles a tie, so the order of reading never counts.
func (c dirClaim) outweighs(d dirClaim) bool {
	later := cmp.Or(strings.Compare(c.seen, d.seen), strings.Compare(c.id, d.id)) > 0
	switch {
	case c.row != d.row:
		return c.row
	case !c.row && (c.url == "") != (d.url == ""):
		return c.url != ""
	}
	return later
}

// buildProjects makes one project of all old rows with one URL, as two machines had a
// row each for a repository they share, and one of each repository only records name.
// What a directory is of is settled here from all of them, before any binding asks.
func (b *builder) buildProjects(ctx context.Context) error {
	b.projects, b.byDir = map[string]project{}, map[string]dirClaim{}
	made := map[string]*projectRow{}
	if err := b.rowProjects(ctx, made); err != nil {
		return err
	}
	named, err := b.namedProjects()
	if err != nil {
		return err
	}
	for id, p := range named {
		// One that is only named as the directory of another is none of its own.
		if _, ok := made[id]; !ok && (p.url != "" || p.dir == "" || b.byDir[p.dir].id == id) {
			made[id] = p
			b.rep.Counts["repositories only a binding named"]++
		}
	}
	for key, stamp := range b.stamps {
		url, ok := strings.CutPrefix(key, answerKeys)
		p := projectAt("", url, "")
		if _, known := made[p.id]; !ok || known {
			continue
		}
		// An answer was taken back for a repository whose row is gone. The stamp
		// still has to win over the older answer.
		made[p.id] = &projectRow{project: p, label: db.ProjectLabel(p.url, ""), firstSeen: b.now.Format(newTime),
			answer: answer{machine: stamp.machine}}
	}
	for _, id := range slices.Sorted(maps.Keys(made)) {
		if err := b.putProject(ctx, *made[id]); err != nil {
			return err
		}
	}
	// The directories name the projects, so they follow them.
	for _, dir := range slices.Sorted(maps.Keys(b.byDir)) {
		if err := b.shared.put(ctx, "project_dir", values{"common_dir": dir, "project_id": b.byDir[dir].id}); err != nil {
			return err
		}
	}
	b.rep.Counts["repositories"] = len(made)
	return nil
}

func (b *builder) rowProjects(ctx context.Context, made map[string]*projectRow) error {
	_, err := b.old.each(ctx, "repo", func(row oldRow) error {
		c := cellReader{row: row}
		id, url, dir, machine := c.text("id"), c.optional("origin_url"), c.optional("common_dir"), b.old.machineOf(row)
		p := projectAt(machine, url, dir)
		next := projectRow{project: p, label: db.ProjectLabel(p.url, dir), firstSeen: b.shared.timed(&c, "first_seen"),
			answer: answer{textOrNull(c.optional("mastermind_consent")), b.shared.timedOrNull(&c, "consent_at"), machine, machine == b.old.self}}
		if c.err != nil {
			return c.err
		}
		b.projects[id] = p
		if machine == b.old.self && dir != "" {
			b.claimDir(dir, dirClaim{project: p, row: true, seen: next.firstSeen})
		}
		if was, ok := made[p.id]; ok {
			b.rep.Changed[changeMerged]++
			b.mergeProject(was, next)
		} else {
			made[p.id] = &next
		}
		return nil
	})
	return err
}

// namedProjects are the repositories the records name, by id. Each is as old as the
// first binding that named it.
func (b *builder) namedProjects() (map[string]*projectRow, error) {
	named := map[string]*projectRow{}
	for _, m := range b.all {
		if m.Record == nil {
			continue
		}
		docs, err := b.documents(m)
		if err != nil {
			return nil, err
		}
		url, dir := store.RepositoryOf(docs.Binding)
		if url == "" && dir == "" {
			continue
		}
		seen := noTime
		if m.Record.CreatedAt != "" {
			if seen, err = timeOf(m.Record.CreatedAt); err != nil {
				return nil, fmt.Errorf("binding %s: created_at: %w", m.ID, err)
			}
		}
		own := m.Record.Machine == b.old.self
		p := projectAt(m.Record.Machine, url, dir)
		if own && dir != "" {
			b.claimDir(dir, dirClaim{project: p, seen: seen})
		}
		next := &projectRow{project: p, label: db.ProjectLabel(p.url, dir), firstSeen: seen, answer: answer{machine: m.Record.Machine, own: own}}
		if own && url == "" {
			next.dir = dir
		}
		if was, ok := named[p.id]; ok {
			b.mergeProject(was, *next)
		} else {
			named[p.id] = next
		}
	}
	return named, nil
}

func (b *builder) mergeProject(into *projectRow, p projectRow) {
	into.firstSeen = min(into.firstSeen, p.firstSeen)
	stands, gives := into.answer, p.answer
	if gives.own && !stands.own || gives.own == stands.own && atOf(gives.at) > atOf(stands.at) {
		stands, gives = gives, stands
	}
	into.answer = stands
	if gives.consent != nil && gives.consent != stands.consent {
		b.rep.note("repository %s: the answer %v of machine %s gave way to this machine's own or to a newer one", into.url, gives.consent, gives.machine)
	}
}

func atOf(at any) string { text, _ := at.(string); return text }

// claimDir takes in a word on whose directory dir is.
func (b *builder) claimDir(dir string, c dirClaim) {
	was, ok := b.byDir[dir]
	if ok && was.id != c.id && was.row && c.row {
		b.rep.note("directory %s had two repositories, %s and %s, and is of the one that was seen last", dir, was.id, c.id)
	}
	if !ok || c.outweighs(was) {
		b.byDir[dir] = c
	}
}

func (b *builder) putProject(ctx context.Context, p projectRow) error {
	stamp := oldStamp{machine: p.machine}
	if p.url != "" { // one without a remote is of its machine alone
		stamp.machine = b.teller(p.machine)
	}
	if s, ok := b.stamps[answerKeys+p.url]; ok && p.url != "" {
		stamp = s
	}
	return b.shared.put(ctx, "project", values{"id": p.id, "origin_url": textOrNull(p.url), "label": p.label, "first_seen": p.firstSeen,
		"machine": stamp.machine, "consent": p.consent, "consent_at": p.at, "stamp": int64(stamp.stamp)})
}

// projectOf is the project of a repository a binding names.
func (b *builder) projectOf(machine, url, dir string) project {
	switch {
	case url == "" && dir == "":
		return project{}
	case url == "" && machine == b.old.self:
		return b.byDir[dir].project
	}
	return projectAt(machine, url, dir)
}

type sessionKey struct{ machine, kind, session string }

// buildSessions gives every harness session one row. The old version kept two for
// one that was first seen before rows named a machine.
func (b *builder) buildSessions(ctx context.Context) error {
	b.sessions, b.bySelf = map[string]string{}, map[sessionKey]string{}
	rows := map[sessionKey]values{}
	var order []sessionKey
	if _, err := b.old.each(ctx, "mastermind", func(row oldRow) error {
		c := cellReader{row: row}
		k := sessionKey{b.old.machineOf(row), c.text("harness_kind"), c.text("session_id")}
		id, first, last := c.text("id"), b.shared.timed(&c, "first_seen"), b.shared.timed(&c, "last_seen")
		locator := textOrNull(c.optional("transcript_locator"))
		if c.err != nil {
			return c.err
		}
		was, ok := rows[k]
		if !ok {
			rows[k] = values{"id": id, "machine": k.machine, "harness_kind": k.kind, "session_id": k.session,
				"transcript_locator": locator, "first_seen": first, "last_seen": last}
			order = append(order, k)
			b.sessions[id], b.bySelf[k] = id, id
			return nil
		}
		b.rep.Changed[changeMerged]++
		b.rep.note("session %s and %s are one, which is %s now", was["id"], id, was["id"])
		b.sessions[id] = was["id"].(string)
		if last > was["last_seen"].(string) && locator != nil || was["transcript_locator"] == nil {
			was["transcript_locator"] = locator
		}
		was["first_seen"], was["last_seen"] = min(was["first_seen"].(string), first), max(was["last_seen"].(string), last)
		return nil
	}); err != nil {
		return err
	}
	for _, k := range order {
		if err := b.shared.put(ctx, "session", rows[k]); err != nil {
			return err
		}
	}
	b.rep.Counts["sessions"] = len(order)
	return nil
}

func (b *builder) buildInstallations(ctx context.Context) error {
	_, err := b.old.each(ctx, "installation", func(row oldRow) error {
		c := cellReader{row: row}
		v := rawOf(row, "id")
		v["name"], v["first_seen"] = row.cell("label"), b.shared.timed(&c, "first_seen")
		if c.err != nil {
			return c.err
		}
		b.rep.Counts["machines"]++
		b.rep.Dropped["times a machine was last seen, which nothing reads"]++
		return b.shared.put(ctx, "machine", v)
	})
	return err
}

// stampOf is the stamp of an edit nobody stamped, which is when it was made.
func stampOf(at time.Time) (hlc.Stamp, error) {
	if at.UnixMilli() < 1 {
		return 0, nil
	}
	s, err := hlc.Next(&clockAt{}, at)
	if err != nil {
		return 0, fmt.Errorf("stamp an edit: %w", err)
	}
	return s, nil
}

// clockAt is the position of a clock that has issued nothing.
type clockAt struct{}

func (*clockAt) Get() (string, bool, error) { return "", false, nil }
func (*clockAt) Put(string) error           { return nil }
