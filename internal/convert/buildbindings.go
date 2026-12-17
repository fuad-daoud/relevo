package convert

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/store"
)

// oldExtras is what a binding's old_row holds: everything the old files said of it
// that has no other place, by where they said it.
type oldExtras struct {
	// History are the columns of the history's row that differ from the record or
	// have no place, its id among them.
	History map[string]any `json:"history,omitempty"`
	// Record are the columns of the record's row.
	Record map[string]any `json:"record,omitempty"`
	// Document are the parts of the record's document, and Live those of its live
	// one, by their path.
	Document map[string]any `json:"record_json,omitempty"`
	Live     map[string]any `json:"live,omitempty"`
}

func (b *builder) documents(m matched) (store.OldDocuments, error) {
	c := cellReader{row: m.Record.Row}
	out, err := store.FromOldRecord(c.bytes("record_json"), b.live[m.ID], c.optional("archived_at") != "")
	if err = errors.Join(c.err, err); err != nil {
		return store.OldDocuments{}, fmt.Errorf("binding %s: %w", m.ID, err)
	}
	return out, nil
}

func (b *builder) buildBindings(ctx context.Context) error {
	b.own = map[bindingKey]project{}
	for _, light := range b.all {
		m, err := light.wholeLogs(ctx)
		if err != nil {
			return err
		}
		b.rep.Counts["events"] += len(m.Events)
		one, err := b.bindingOf(m, b.offList[m.ID])
		if err != nil {
			return err
		}
		b.placeBinding(m, &one)
		extras, err := json.Marshal(one.extras)
		if err != nil {
			return fmt.Errorf("binding %s: %w", m.ID, err)
		}
		if string(extras) != "{}" {
			one.row["old_row"] = string(extras)
		}
		if err := b.shared.put(ctx, "binding", one.row); err != nil {
			return err
		}
		if err := b.buildRounds(ctx, m, one); err != nil {
			return err
		}
		if err := b.buildEvents(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

// sameNames finds the records that cannot stay on the live list because a newer one
// has their name. The old files could hold two: rows without a machine are this one's, and
// so can a row be that names it. Nothing else may decide this again: the folder of the
// name goes to the one that stays.
func (b *builder) sameNames() (map[string]bool, error) {
	newest := map[bindingKey]string{}
	at := map[string]string{}
	removed := map[string]bool{}
	for _, m := range b.all {
		if m.Record == nil {
			continue
		}
		c := cellReader{row: m.Record.Row}
		archived, updated := c.optional("archived_at"), c.text("updated_at")
		if c.err != nil {
			return nil, c.err
		}
		if archived != "" {
			continue
		}
		at[m.ID] = updated
		k := bindingKey{m.Record.Machine, m.Record.Owner, m.Record.Name}
		other, ok := newest[k]
		if !ok {
			newest[k] = m.ID
			continue
		}
		stays, goes := other, m.ID
		if laterOf(updated, at[other]) == updated {
			stays, goes = m.ID, other
		}
		newest[k], removed[goes] = stays, true
		b.rep.Changed[changeSameName]++
		b.rep.note("binding %s is off the live list: %s has its name %q and is newer", goes, stays, k.name)
	}
	return removed, nil
}

// newBinding is a binding's row with what its rounds repeat.
type newBinding struct {
	row    values
	extras oldExtras
	b      store.Binding
}

// bindingOf makes the row of a binding. One without a record is finished, and its
// document says what the history's columns did.
func (b *builder) bindingOf(m matched, offList bool) (newBinding, error) {
	if m.Record == nil {
		return b.finishedBinding(m)
	}
	docs, err := b.documents(m)
	if err != nil {
		return newBinding{}, err
	}
	row := m.Record.Row
	c := cellReader{row: row}
	one := newBinding{b: docs.Binding, extras: oldExtras{History: m.HistoryOnly}}
	one.row = values{"id": m.ID, "machine": m.Record.Machine, "owner": m.Record.Owner, "name": m.Record.Name,
		"state": c.text("state"), "round": c.integer("round"), "cwd": c.optional("cwd"), "doc": docs.Doc, "local_doc": docs.Local,
		"feature": textOrNull(docs.Binding.Feature), "ticket": textOrNull(docs.Binding.Ticket), "server": textOrNull(docs.Binding.Builder.Server),
		"created_at": b.shared.timed(&c, "created_at"), "updated_at": b.shared.timed(&c, "updated_at"),
		"link_machine": c.optional("link_origin"), "link_id": c.optional("link_id"), "removed_at": b.shared.timedOrNull(&c, "archived_at")}
	if one.row["state"] == string(store.StateDone) {
		one.row["finished_at"] = one.row["updated_at"]
	}
	if offList {
		one.row["removed_at"] = one.row["updated_at"]
	}
	if c.err != nil {
		return newBinding{}, c.err
	}
	one.extras.Record = recordExtras(row, m.Record.Machine, docs.Binding)
	if !decodesWhole(c.text("record_json")) {
		b.rep.Changed[changeText]++
		b.rep.note("binding %s: its document had characters that are no UTF-8", m.ID)
	}
	old, err := parseJSON(c.text("record_json"))
	if err != nil {
		return newBinding{}, fmt.Errorf("binding %s: %w: %w", m.ID, errOldValue, err)
	}
	if one.extras.Document, err = leftOf(renamed(old), docs.Doc, docs.Local, docs.Live); err != nil {
		return newBinding{}, fmt.Errorf("binding %s: %w", m.ID, err)
	}
	if overlay, ok := b.live[m.ID]; ok {
		if old, err = parseJSON(string(overlay)); err != nil {
			return newBinding{}, fmt.Errorf("binding %s: %w: %w", m.ID, errOldValue, err)
		}
		if one.extras.Live, err = liveLeft(old, docs.Live); err != nil {
			return newBinding{}, fmt.Errorf("binding %s: %w", m.ID, err)
		}
	}
	return one, nil
}

// recordExtras are the columns of a record that the new row says otherwise or not.
func recordExtras(row oldRow, machine string, doc store.Binding) map[string]any {
	out := map[string]any{}
	if origin := raw(row, "origin"); origin != machine {
		out["origin"] = origin // it was made on another machine, or on none it named
	}
	if at := raw(row, "viewed_at"); at != nil && at != "" && (doc.ViewedAt == nil || instant(at.(string)) != instant(doc.ViewedAt.Format(time.RFC3339Nano))) {
		out["viewed_at"] = at
	}
	for col, said := range map[string]string{"state": string(doc.State), "name": doc.Name, "cwd": doc.CWD} {
		if raw(row, col) != said {
			out["document's "+col] = said
		}
	}
	return out
}

// finishedBinding makes a binding of a history row alone.
func (b *builder) finishedBinding(m matched) (newBinding, error) {
	h := m.History
	c := cellReader{row: h.Row}
	doc := store.Binding{Name: h.Name, State: store.StateDone, Archived: c.optional("archived_at") != "",
		Feature: c.optional("feature"), Ticket: c.optional("ticket"), CWD: c.optional("cwd"), Worktree: c.optional("worktree"),
		Branch: c.optional("branch"), Base: c.optional("base_commit"), Tier: c.optional("tier"), Gate: c.optional("gate"),
		MasterMindID: c.optional("mastermind_id"), Shape: store.ShapeWriter, Format: store.StoredFormat(store.BindingFormat)}
	doc.Builder.Mode, doc.Builder.Server = store.Mode(c.optional("builder_mode")), c.optional("server")
	for _, n := range h.Rounds {
		doc.Round = max(doc.Round, n)
	}
	for _, e := range h.Events {
		doc.Round = max(doc.Round, e.Round)
	}
	created := b.shared.timed(&c, "created_at")
	at, err := time.Parse(time.RFC3339Nano, m.RemovedAt)
	if err = errors.Join(c.err, err); err != nil {
		return newBinding{}, fmt.Errorf("binding %s: when it ended: %w: %w", h.ID, errOldValue, err)
	}
	removed := at.UTC().Format(newTime)
	doc.CreatedAt, _ = time.Parse(newTime, created) // both were just written so
	doc.UpdatedAt, _ = time.Parse(newTime, removed)
	text, err := json.Marshal(doc)
	if err != nil {
		return newBinding{}, fmt.Errorf("binding %s: %w", h.ID, err)
	}
	docs, err := store.FromOldRecord(text, nil, doc.Archived)
	if err != nil {
		return newBinding{}, fmt.Errorf("binding %s: %w", h.ID, err)
	}
	one := newBinding{b: doc, extras: oldExtras{History: map[string]any{}}}
	for _, col := range h.Row.table.cols {
		if v := raw(h.Row, col); v != nil {
			one.extras.History[col] = v
		}
	}
	one.row = values{"id": h.ID, "machine": h.Machine, "owner": "", "name": h.Name, "state": string(store.StateDone), "round": doc.Round,
		"cwd": doc.CWD, "doc": docs.Doc, "local_doc": docs.Local, "feature": textOrNull(doc.Feature), "ticket": textOrNull(doc.Ticket),
		"server": textOrNull(doc.Builder.Server), "created_at": created, "updated_at": removed, "finished_at": removed, "removed_at": removed}
	return one, nil
}

// placeBinding says which repository and which session a binding is of. The
// repository is the one its record names, else the history's, else the bare one of a
// server.
func (b *builder) placeBinding(m matched, one *newBinding) {
	var p project
	if ref := one.b.RepoRef; m.History != nil && (ref == nil || ref.OriginURL == "" && ref.CommonDir == "") {
		c := cellReader{row: m.History.Row}
		if id := c.optional("repo_id"); id != "" {
			var ok bool
			if p, ok = b.projects[id]; !ok {
				b.rep.note("binding %s names a repository with no row, %s", m.ID, id)
			}
		}
	}
	if p.id == "" {
		url, dir := store.RepositoryOf(one.b)
		p = b.projectOf(one.row["machine"].(string), url, dir)
	}
	one.row["project"], one.row["project_url"] = textOrNull(p.id), textOrNull(p.url)
	k := bindingKey{one.row["machine"].(string), one.row["owner"].(string), one.row["name"].(string)}
	if _, ok := b.own[k]; !ok || one.row["removed_at"] == nil {
		b.own[k] = p
	}

	session := b.bySelf[sessionKey{one.row["machine"].(string), one.b.MasterMind.Kind, one.b.MasterMind.SessionID}]
	if m.History != nil {
		c := cellReader{row: m.History.Row}
		session = cmp.Or(b.sessions[c.optional("mastermind_id")], session)
	}
	one.row["mastermind_id"] = textOrNull(cmp.Or(session, one.b.MasterMindID))
}

// openRound is the round of a served binding that has not closed, 0 for none.
func (one newBinding) openRound() int {
	if one.b.State == store.StateActive {
		return one.b.Round
	}
	return 0
}

// servedRounds are the closed rounds a server holds for its client. The client has
// confirmed none of them to this version, and both of its machines are to ask again.
func (one newBinding) servedRounds(closed map[int]string) map[int]string {
	out := map[int]string{}
	last := 0
	if one.b.Serve != nil {
		last = one.b.Serve.ClosedRound
	}
	for n, at := range closed {
		if last > 0 && n <= last || last == 0 && n != one.openRound() {
			out[n] = at
		}
	}
	if _, ok := out[last]; !ok && last > 0 {
		out[last] = one.row["updated_at"].(string)
	}
	return out
}

func sortedRounds[V any](of map[int]V) []int {
	var out []int
	for n := range of {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}
