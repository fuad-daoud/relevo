package db

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/entry"
)

// How a change becomes an entry. A function here that writes a shared row says so first,
// with one of the touch functions, which note what the row was. Before the transaction
// commits, tell reads what became of the rows and adds the entries that are due. So an
// entry commits with its change or not at all, and only a machine that lost its key has none
// for a change, see ErrKeyLost. One transaction makes at most one entry of
// a key whatever it does on the way, and no caller has to remember it.
//
// A row that another machine wrote, and one that belongs to a client of this server or is
// a limit of this server, make no entry.

// news is what one transaction did to the shared rows, in the order it began to. It is nil
// on a handle that has no list.
type news struct {
	// renamed is whether this machine has another name now.
	renamed  bool
	projects touched[string, projectFacts]
	settings touched[string, Setting]
	limits   touched[limitKey, struct{}]
	bindings touched[string, bindingNews]
	chains   touched[string, entry.ChainState]
}

type limitKey struct{ scope, subject string }

// touched is the rows of one table that a transaction wrote, each with what it was: nil
// for a row that was not there.
type touched[K comparable, V any] struct {
	keys []K
	was  map[K]*V
}

func (s *touched[K, V]) has(key K) bool {
	_, ok := s.was[key]
	return ok
}

func (s *touched[K, V]) add(key K, was *V) {
	if s.was == nil {
		s.was = map[K]*V{}
	}
	s.keys = append(s.keys, key)
	s.was[key] = was
}

// bindingNews is what a binding was, and what happened to its rounds since.
type bindingNews struct {
	// was is nil for a binding that was not there.
	was *entry.BindingState
	// foreign is a binding that makes no entry.
	foreign bool
	rounds  map[int]*roundNews
	// unsettled are the rounds with a file that is still being written.
	unsettled []int
}

type roundNews struct {
	was     entry.RoundState
	changed bool
}

// change notes that a round, its log or its files are others now. A nil receiver is a
// round that makes no entry.
func (r *roundNews) change(did bool) {
	if r != nil && did {
		r.changed = true
	}
}

func (t *Tx) touchSetting(key string) error {
	if t.news == nil || t.news.settings.has(key) {
		return nil
	}
	was, err := t.setting(key)
	if err != nil {
		return err
	}
	t.news.settings.add(key, was)
	return nil
}

// touchLimit leaves out the limits a server keeps for its clients, as their bindings are:
// each client's own machine tells of those its rounds hit.
func (t *Tx) touchLimit(scope, subject string) {
	if scope == ServeScope {
		return
	}
	if k := (limitKey{scope, subject}); t.news != nil && !t.news.limits.has(k) {
		t.news.limits.add(k, nil)
	}
}

func (t *Tx) touchProject(id string) error {
	if t.news == nil || t.news.projects.has(id) {
		return nil
	}
	was, err := t.projectFacts(id)
	if err != nil {
		return err
	}
	t.news.projects.add(id, was)
	return nil
}

func (t *Tx) touchBinding(id string) (*bindingNews, error) {
	if t.news == nil {
		return &bindingNews{foreign: true}, nil
	}
	if !t.news.bindings.has(id) {
		row, ok, err := t.bindingRow(id)
		if err != nil {
			return nil, err
		}
		b := &bindingNews{rounds: map[int]*roundNews{}}
		if ok {
			b.foreign = !t.tells(row.Machine, row.Owner)
			b.was = stateOf(row)
		}
		t.news.bindings.add(id, b)
	}
	return t.news.bindings.was[id], nil
}

// touchRound is for a write to a round, to its log or to its files. The caller tells what
// it returns whether the write changed anything.
func (t *Tx) touchRound(bindingID string, n int) (*roundNews, error) {
	b, err := t.touchBinding(bindingID)
	if err != nil || b.foreign || n < 1 {
		return nil, err
	}
	if r, ok := b.rounds[n]; ok {
		return r, nil
	}
	r := &roundNews{}
	if b.was != nil {
		if r.was, err = t.roundState(bindingID, n); err != nil {
			return nil, err
		}
	}
	b.rounds[n] = r
	return r, nil
}

func (t *Tx) touchChain(id string) error {
	if t.news == nil || t.news.chains.has(id) {
		return nil
	}
	c, ok, err := t.chainByID(id)
	if err != nil {
		return err
	}
	var was *entry.ChainState
	if ok && t.tells(c.Machine, c.Owner) {
		state, err := t.chainState(c)
		if err != nil {
			return err
		}
		was = &state
	}
	t.news.chains.add(id, was)
	return nil
}

// touchRowsOf is touch for every row of a table that names a project.
func (t *Tx) touchRowsOf(table, project string, touch func(id string) error) error {
	if t.news == nil {
		return nil
	}
	rows, err := t.conn.QueryContext(t.ctx, `SELECT id FROM `+table+` WHERE project = ? AND `+machineScope, project, t.machine)
	if err != nil {
		return fmt.Errorf("db: rows of project %s: %w", project, mapBusy(err))
	}
	ids, err := collectRows(rows, scanString)
	if err != nil {
		return fmt.Errorf("db: rows of project %s: %w", project, mapBusy(err))
	}
	for _, id := range ids {
		if err := touch(id); err != nil {
			return err
		}
	}
	return nil
}

// tells reports whether this machine is the one that tells of a row.
func (t *Tx) tells(machine, owner string) bool { return machine == t.machine && owner == "" }

// errAllTold ends tell when its first entry opened the list: the list begins with all that
// is stored, the changes of this transaction included.
var errAllTold = errors.New("the list was opened with it")

// tell adds the entries that are due for what this transaction did.
func (t *Tx) tell(now time.Time) error {
	if t.news == nil {
		return nil
	}
	// Adding entries writes no shared row that could make another.
	n := t.news
	t.news = nil
	err := t.tellNews(now, n)
	switch {
	case errors.Is(err, errAllTold):
		return nil
	case errors.Is(err, ErrKeyLost):
		return t.endList(t.machine)
	}
	return err
}

func (t *Tx) tellNews(now time.Time, n *news) error {
	if n.renamed {
		if err := t.add(now, entry.KindMachine, t.machine, nil, nil); err != nil {
			return err
		}
	}
	// What a later row names comes before it.
	for _, id := range n.projects.keys {
		if err := t.tellProject(now, id, n.projects.was[id]); err != nil {
			return err
		}
	}
	for _, key := range n.settings.keys {
		if err := t.tellSetting(now, key, n.settings.was[key]); err != nil {
			return err
		}
	}
	for _, k := range n.limits.keys {
		if err := t.tellLimit(now, k); err != nil {
			return err
		}
	}
	for _, id := range n.bindings.keys {
		if err := t.tellBinding(now, id, n.bindings.was[id]); err != nil {
			return err
		}
	}
	for _, id := range n.chains.keys {
		if err := t.tellChain(now, id, n.chains.was[id]); err != nil {
			return err
		}
	}
	return nil
}

// add appends an entry, and returns errAllTold when that opened the list. A nil value is
// this machine's own entry.
func (t *Tx) add(now time.Time, kind entry.Kind, key string, value any, files []string) error {
	opened, err := t.openList(now)
	switch {
	case err != nil:
		return err
	case opened:
		return errAllTold
	case value == nil:
		return t.tellMachine(now)
	}
	_, err = t.appendEntry(now, kind, key, value, files)
	return err
}

func (t *Tx) tellProject(now time.Time, id string, was *projectFacts) error {
	p, err := t.projectFacts(id)
	if err != nil || p == nil || p.machine != t.machine || (was != nil && *was == *p) {
		return err
	}
	if served, err := t.onlyServed(id); err != nil || served {
		return err
	}
	return t.add(now, entry.KindProject, id, p.value(), nil)
}

func (t *Tx) tellSetting(now time.Time, key string, was *Setting) error {
	s, err := t.setting(key)
	if err != nil || s == nil || s.Machine != t.machine || (was != nil && sameEdit(*was, *s)) {
		return err
	}
	return t.add(now, entry.KindSetting, key, settingValue(was, *s), nil)
}

// sameEdit reports whether a setting only got another place in its list, which is told
// as the order of that list.
func sameEdit(a, b Setting) bool {
	return a.Stamp == b.Stamp && a.Machine == b.Machine && a.Removed == b.Removed && string(a.Value) == string(b.Value)
}

func (t *Tx) tellLimit(now time.Time, k limitKey) error {
	l, err := t.limit(k)
	if err != nil || l.Machine != t.machine {
		return err
	}
	return t.add(now, entry.KindLimit, k.scope+"/"+k.subject, limitEntry(l), nil)
}

func (t *Tx) tellBinding(now time.Time, id string, b *bindingNews) error {
	if b.foreign {
		return nil
	}
	row, ok, err := t.bindingRow(id)
	if err != nil || !ok || !t.tells(row.Machine, row.Owner) {
		return err
	}
	is := *stateOf(row)
	if entry.BindingDue(b.was, is) {
		if err := t.tellProjectOf(now, row); err != nil {
			return err
		}
		if err := t.add(now, entry.KindBinding, id, bindingValue(row), nil); err != nil {
			return err
		}
	}
	rounds, err := t.roundsToTell(id, b, is)
	if err != nil {
		return err
	}
	for _, n := range rounds {
		if err := t.tellRound(now, id, n, b, is); err != nil {
			return err
		}
	}
	return nil
}

// tellProjectOf tells of a binding's project when no entry did: one that was only a
// client's until now.
func (t *Tx) tellProjectOf(now time.Time, row Binding) error {
	if row.Project == "" {
		return nil
	}
	if told, err := t.told(entry.KindProject, row.Project); err != nil || told {
		return err
	}
	return t.tellProject(now, row.Project, nil)
}

// roundsToTell returns the rounds that may have news: the ones that were written to, and
// when the binding went on, finished or left the live list, every one that ended by that.
func (t *Tx) roundsToTell(id string, b *bindingNews, is entry.BindingState) ([]int, error) {
	var out []int
	for n := range b.rounds {
		out = append(out, n)
	}
	if was := b.was; was == nil || was.Round != is.Round || was.Done != is.Done || was.Removed != is.Removed {
		from := is.Round
		if was != nil {
			from = min(from, was.Round)
		}
		rows, err := t.conn.QueryContext(t.ctx, `SELECT number FROM round WHERE binding_id = ?1 AND number >= ?2
			UNION SELECT number FROM round WHERE binding_id = ?1 AND owes_entry = 1`, id, from)
		if err != nil {
			return nil, fmt.Errorf("db: rounds of %s: %w", id, mapBusy(err))
		}
		ended, err := collectRows(rows, scanInt)
		if err != nil {
			return nil, fmt.Errorf("db: rounds of %s: %w", id, mapBusy(err))
		}
		out = append(out, ended...)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func (t *Tx) tellRound(now time.Time, id string, n int, b *bindingNews, is entry.BindingState) error {
	c := entry.RoundChange{Number: n, WasOf: b.was, IsOf: is, Unsettled: slices.Contains(b.unsettled, n)}
	var err error
	if c.After, err = t.roundState(id, n); err != nil {
		return err
	}
	if r := b.rounds[n]; r != nil {
		c.Before, c.Changed = r.was, r.changed
	} else {
		c.Before = c.After
	}
	phase, owes := entry.RoundDue(c)
	if owes != c.After.Owes {
		if _, err := t.exec(`UPDATE round SET owes_entry = ? WHERE binding_id = ? AND number = ?`, owes, id, n); err != nil {
			return fmt.Errorf("db: round %d of %s: %w", n, id, mapBusy(err))
		}
	}
	if phase == "" {
		return nil
	}
	return t.addRound(now, id, n, phase)
}

func (t *Tx) addRound(now time.Time, id string, n int, phase entry.Phase) error {
	value, files, err := t.roundValue(id, n, phase)
	if err != nil {
		return err
	}
	return t.add(now, entry.KindRound, fmt.Sprintf("%s/%d", id, n), value, files)
}

func (t *Tx) tellChain(now time.Time, id string, was *entry.ChainState) error {
	c, ok, err := t.chainByID(id)
	if err != nil || !ok || !t.tells(c.Machine, c.Owner) {
		return err
	}
	is, err := t.chainState(c)
	if err != nil || !entry.ChainDue(was, is) {
		return err
	}
	value, err := t.chainValue(c)
	if err != nil {
		return err
	}
	return t.add(now, entry.KindChain, id, value, nil)
}
