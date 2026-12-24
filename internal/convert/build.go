package convert

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// place is a round in the new store.
type place struct {
	binding string
	number  int
}

// builder fills the new stores from the old files.
type builder struct {
	old      *oldReader
	dir      string
	serve    string
	now      time.Time
	progress func(string)
	rep      *Report

	shared, private *sink

	stamps   map[string]oldStamp
	machines map[string]bool // those that will tell of what they made
	all      []matched
	offList  map[string]bool     // what sameNames found
	projects map[string]project  // by the old row's id
	byDir    map[string]dirClaim // what each directory of this machine is of
	sessions map[string]string   // the new id by the old one
	bySelf   map[sessionKey]string
	rounds   map[string]place // by the old round row's id
	// roundRows are the history's rounds by its binding's id, and roundTime is when
	// each ended, or began, by its own.
	roundRows map[string][]oldRow
	roundTime map[string]string
	// names are the files of each binding, by its id.
	names map[string]map[string]bool
	// own are the projects by the binding they were found for, for the chains.
	own  map[bindingKey]project
	live map[string][]byte // what v0.27.3 kept beside a record, by its id
}

type bindingKey struct{ machine, owner, name string }

func (b *builder) build(ctx context.Context) error {
	if err := b.prepare(ctx); err != nil {
		return err
	}
	return b.write(ctx)
}

// prepare makes empty stores in b.dir and takes in what more than one group needs.
func (b *builder) prepare(ctx context.Context) error {
	// Open refuses a folder that is not there yet while an old database lies beside it.
	if err := os.Mkdir(b.dir, 0o700); err != nil {
		return err
	}
	// Without a machine it writes no row of its own.
	d, err := db.Open(b.dir, db.Options{})
	if err != nil {
		return err
	}
	if err := d.Close(); err != nil {
		return err
	}
	return b.read(ctx)
}

// write fills the stores. The files come first: a row may only name a file that is on
// the disk.
func (b *builder) write(ctx context.Context) (err error) {
	if b.shared, err = openSink(db.SharedPath(b.dir), b.rep); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, b.shared.pool.Close()) }()
	if b.private, err = openSink(db.PrivatePath(b.dir), b.rep); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, b.private.pool.Close()) }()

	b.progress("saving the files")
	files, err := b.saveFiles(ctx)
	if err != nil {
		return err
	}
	b.names = map[string]map[string]bool{}
	for _, f := range files {
		if b.names[f.binding] == nil {
			b.names[f.binding] = map[string]bool{}
		}
		b.names[f.binding][f.name] = true
	}
	b.progress("writing the history")
	for _, group := range []struct {
		to *sink
		do func(context.Context) error
	}{
		{b.shared, b.buildProjects},
		{b.shared, b.buildSessions},
		{b.shared, b.buildInstallations},
		{b.shared, b.buildBindings},
		{b.shared, func(ctx context.Context) error { return b.buildRoundFiles(ctx, files) }},
		{b.shared, b.buildChains},
		{b.shared, b.buildSettings},
		{b.shared, b.buildSharedLimits},
		{b.shared, b.buildMeta},
		{b.private, b.buildPrivate},
	} {
		if err := group.to.group(ctx, func() error { return group.do(ctx) }); err != nil {
			return err
		}
	}
	return b.countDropped(ctx)
}

// read takes in the bindings and their rounds, and what rows of several tables name.
func (b *builder) read(ctx context.Context) error {
	b.progress("reading the old databases")
	old, err := b.old.bindings(ctx)
	if err != nil {
		return err
	}
	// Their parent is gone, so nothing says whose they are, and no rule allows to
	// drop them either.
	if n := len(old.Orphans); n > 0 {
		first := old.Orphans[0]
		return fmt.Errorf("%d rows belong to nothing, the first is %s %s of %s: %w", n, first.Table, first.Key, first.Parent, errOldValue)
	}
	if b.all, err = matchBindings(old); err != nil {
		return err
	}
	b.machines = map[string]bool{b.old.self: true}
	for _, m := range b.all {
		if m.Record != nil && m.Record.Owner == "" {
			b.machines[m.Record.Machine] = true
		}
	}
	if b.stamps, err = b.readStamps(ctx); err != nil {
		return err
	}
	if b.offList, err = b.sameNames(); err != nil {
		return err
	}
	b.rounds, b.roundRows, b.roundTime = map[string]place{}, map[string][]oldRow{}, map[string]string{}
	newID := map[string]string{}
	for _, m := range b.all {
		if m.History != nil {
			newID[m.History.ID] = m.ID
		}
		b.countMatch(m)
	}
	if _, err := b.old.each(ctx, "round", func(row oldRow) error {
		c := cellReader{row: row}
		id, parent := c.text("id"), c.text("binding_id")
		b.rounds[id] = place{binding: newID[parent], number: int(c.integer("number"))}
		b.roundRows[parent] = append(b.roundRows[parent], row)
		b.roundTime[id] = cmp.Or(c.optional("closed_at"), c.text("started_at"), noTime)
		return c.err
	}); err != nil {
		return err
	}
	return b.readLive(ctx)
}

func (b *builder) countMatch(m matched) {
	switch {
	case m.History == nil:
		b.rep.Counts["bindings with a record only"]++
	case m.Record == nil:
		b.rep.Counts["bindings known from the history only"]++
	default:
		b.rep.Counts["bindings with a record and a history"]++
	}
	b.rep.Counts["bindings"]++
	if m.Unclear != "" {
		b.rep.note("binding %s stays apart from another of its name and time: %s", m.ID, m.Unclear)
	}
}
