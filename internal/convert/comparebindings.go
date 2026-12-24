package convert

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// home is where a round is in the new store.
type home struct {
	binding string
	number  int
	when    any // it closed, or began
}

// laid is what a binding's old_row says, by where the old files said it.
type laid struct {
	History  map[string]any `json:"history"`
	Record   map[string]any `json:"record"`
	Document map[string]any `json:"record_json"`
	Live     map[string]any `json:"live"`
}

// subject is one binding: its new row, and the old rows it was made of.
type subject struct {
	id       string
	got      newRow
	side     laid
	record   *oldRow
	history  *oldRow
	machine  string
	owner    string
	document map[string]any // the record's, with the names keys have today
	live     map[string]any // the live one, as the record once held its fields
	liveWas  map[string]any // the live one as it was
	liveNow  string         // the new one
}

// logs are the events of one kind of old binding by its id, without what they say: whole
// reads that for one binding at a time.
type logs map[string][]oldRow

func (c *comparer) compareBindings(ctx context.Context) error {
	c.looked["binding"] = true
	subjects, err := c.subjects(ctx)
	if err != nil {
		return err
	}
	c.finished = map[string]bool{}
	c.sharedNames(subjects)
	lives, histories := logs{}, logs{}
	if err := c.group(ctx, "binding_event", "record_id", lives); err != nil {
		return err
	}
	if err := c.group(ctx, "event", "binding_id", histories); err != nil {
		return err
	}
	c.histories = map[string][]oldRow{}
	if err := c.group(ctx, "round", "binding_id", c.histories); err != nil {
		return err
	}
	if err := c.checkPairs(ctx, subjects, lives, histories); err != nil {
		return err
	}
	for _, s := range subjects {
		if s.record != nil {
			c.compareRecord(s)
		} else {
			c.finished[s.id] = true
			log, err := whole(ctx, histories[cellOf(*s.history, "id")])
			if err != nil {
				return err
			}
			c.compareFinished(s, log)
		}
		if s.history != nil {
			c.compareHistory(s)
		}
		c.compareLabels(s)
	}
	if err := c.compareEvents(ctx, subjects, lives, histories); err != nil {
		return err
	}
	return c.compareRounds(ctx, subjects, lives)
}

func (c *comparer) group(ctx context.Context, table, by string, into map[string][]oldRow) error {
	_, err := c.old.each(ctx, table, func(row oldRow) error {
		into[cellOf(row, by)] = append(into[cellOf(row, by)], row.light())
		return nil
	})
	return err
}

// subjects pairs each new row with the old ones it claims to be. A row has the id of
// its record, or of its history when there is no record, and says in old_row which
// history it took in.
func (c *comparer) subjects(ctx context.Context) ([]*subject, error) {
	records, histories := map[string]oldRow{}, map[string]oldRow{}
	for table, into := range map[string]map[string]oldRow{"binding_record": records, "binding": histories} {
		if _, err := c.old.each(ctx, table, func(row oldRow) error { into[cellOf(row, "id")] = row; return nil }); err != nil {
			return nil, err
		}
	}
	lives, err := c.oldLive(ctx)
	if err != nil {
		return nil, err
	}
	news := map[string]string{}
	if err := queryEach(ctx, c.private, func(got newRow) error { news[got.text("binding_id")] = got.text("doc"); return nil },
		`SELECT * FROM live`); err != nil {
		return nil, err
	}
	c.bindings = map[string]newRow{}
	var out []*subject
	err = queryEach(ctx, c.shared, func(got newRow) error {
		s := &subject{id: got.text("id"), got: got}
		c.bindings[s.id] = got
		if text := got.text("old_row"); text != "" {
			dec := json.NewDecoder(strings.NewReader(text))
			dec.UseNumber()
			dec.DisallowUnknownFields()
			if err := dec.Decode(&s.side); err != nil {
				c.differ("binding", s.id, "old_row", "cannot be read")
			}
		}
		if row, ok := records[s.id]; ok {
			s.record = &row
			delete(records, s.id)
			s.machine, s.owner = c.old.machineOf(row), cellOf(row, "owner")
			s.document = modern(objectOf(cellOf(row, "record_json")))
			s.liveWas, s.liveNow = objectOf(lives[s.id]), news[s.id]
			s.live = overrides(s.liveWas)
		}
		if id, _ := s.side.History["id"].(string); id != "" {
			if row, ok := histories[id]; ok {
				s.history = &row
				delete(histories, id)
			} else {
				c.differ("binding", s.id, "old_row", "names a history that is not there, or that another binding took")
			}
		}
		if s.record == nil && s.history == nil {
			c.differ("binding", s.id, "", whatExtra)
			return nil
		}
		if s.record == nil {
			s.machine = c.old.machineOf(*s.history)
		}
		out = append(out, s)
		return nil
	}, `SELECT * FROM binding ORDER BY id`)
	for id := range records {
		c.differ("binding_record", id, "", "no binding was made of it")
	}
	for id := range histories {
		c.differ("binding", id, "", "its history is in no binding")
	}
	return out, err
}

// checkPairs fails for a record and a history that are not one binding, or that are
// and were kept apart.
func (c *comparer) checkPairs(ctx context.Context, subjects []*subject, lives, histories logs) error {
	type who struct{ machine, name, created string }
	records, alone := map[who][]*subject{}, map[who][]*subject{}
	for _, s := range subjects {
		if s.record != nil {
			k := who{s.machine, cellOf(*s.record, "name"), fmt.Sprint(moment(s.record.cell("created_at")))}
			records[k] = append(records[k], s)
			if s.history != nil && k != (who{c.old.machineOf(*s.history), cellOf(*s.history, "name"), fmt.Sprint(moment(s.history.cell("created_at")))}) {
				c.differ("binding", s.id, "old_row", "has the history of another binding")
			}
			continue
		}
		k := who{s.machine, cellOf(*s.history, "name"), fmt.Sprint(moment(s.history.cell("created_at")))}
		alone[k] = append(alone[k], s)
	}
	for k, group := range records {
		for _, s := range group {
			if s.history == nil {
				continue
			}
			if err := c.checkFit(ctx, s, group, lives, histories); err != nil {
				return err
			}
		}
		if rest := alone[k]; len(group) == 1 && len(rest) == 1 && group[0].history == nil {
			own, err := whole(ctx, histories[cellOf(*rest[0].history, "id")])
			if err != nil {
				return err
			}
			if c.sharedEntries(lives[group[0].id], own) > 0 {
				c.differ("binding", group[0].id, "", "is kept apart from its own history, "+rest[0].id)
			}
		}
	}
	return nil
}

// checkFit fails for a history that did other things than the record it was taken for, or
// that fits another of the group, all of one name and time, as well.
func (c *comparer) checkFit(ctx context.Context, s *subject, group []*subject, lives, histories logs) error {
	own, err := whole(ctx, histories[cellOf(*s.history, "id")])
	if err != nil {
		return err
	}
	mine := c.sharedEntries(lives[s.id], own)
	if mine == 0 && len(own) > 0 && len(lives[s.id]) > 0 {
		c.differ("binding", s.id, "old_row", "has the history of a binding that did other things")
	}
	for _, other := range group {
		if other != s && c.sharedEntries(lives[other.id], own) >= max(mine, 1) {
			c.differ("binding", s.id, "old_row", "has a history that fits "+other.id+" as well")
		}
	}
	return nil
}

// entryKey is what the two logs agree on for one entry.
func entryKey(row oldRow, round any) string {
	return fmt.Sprint(round, " ", moment(row.cell("ts")), " ", storedAs(cellOf(row, "kind")), " ", directionToday(storedAs(cellOf(row, "direction"))))
}

// directionToday takes the word the old version renamed for the one it has now. That
// version copied its log into the history by the new word and left the log as it was.
func directionToday(word string) string {
	if word == "to_builder" {
		return "to_runner"
	}
	return word
}

// sharedEntries counts what two logs have in common. The rounds of a history's entries are
// in what they say, so its log must be whole.
func (c *comparer) sharedEntries(live, history []oldRow) int {
	count := map[string]int{}
	for _, row := range live {
		count[entryKey(row, row.cell("round"))]++
	}
	n := 0
	for _, row := range history {
		k := entryKey(row, c.roundOfEntry(row))
		if count[k] > 0 {
			count[k]--
			n++
		}
	}
	return n
}

// sharedNames says which live bindings had to give their name to a newer one.
func (c *comparer) sharedNames(subjects []*subject) {
	type name struct{ machine, owner, name string }
	live := map[name][]*subject{}
	for _, s := range subjects {
		if s.record != nil && cellOf(*s.record, "archived_at") == "" {
			k := name{s.machine, s.owner, cellOf(*s.record, "name")}
			live[k] = append(live[k], s)
		}
	}
	for _, group := range live {
		on := 0
		newest := ""
		for _, s := range group {
			at, _ := moment(s.record.cell("updated_at")).(string)
			newest = max(newest, at)
		}
		for _, s := range group {
			at, _ := moment(s.record.cell("updated_at")).(string)
			if s.got["removed_at"] == nil {
				on++
				if at != newest {
					c.differ("binding", s.id, "removed_at", "is live although a newer one has its name")
				}
			} else if len(group) == 1 || !sameStored(s.got["removed_at"], at) {
				c.differ("binding", s.id, "removed_at", whatOther)
			}
		}
		if on != 1 {
			c.differ("binding", group[0].id, "removed_at", fmt.Sprintf("%d bindings of its name are live", on))
		}
	}
}

// compareRecord compares a binding that has a record, column by column.
func (c *comparer) compareRecord(s *subject) {
	r := *s.record
	want := map[string]any{"id": r.cell("id"), "machine": s.machine, "owner": r.cell("owner"), "name": r.cell("name"), "state": r.cell("state"),
		"round": r.cell("round"), "cwd": cellOf(r, "cwd"), "created_at": moment(r.cell("created_at")), "updated_at": moment(r.cell("updated_at")),
		"link_machine": cellOf(r, "link_origin"), "link_id": cellOf(r, "link_id"), "finished_at": nil, "removed_at": rule(func(any) bool { return true })}
	if cellOf(r, "state") == "done" {
		want["finished_at"] = moment(r.cell("updated_at"))
	}
	if at := cellOf(r, "archived_at"); at != "" {
		want["removed_at"] = moment(at)
	}
	c.columns(s, want)
	c.compareDocuments(s)
	for _, col := range []string{"origin", "viewed_at"} {
		said := cellOf(r, col)
		kept, aside := s.side.Record[col]
		switch {
		case aside && !sameStored(kept, r.cell(col)):
			c.differ("binding", s.id, "old_row", "has another "+col+" than the record")
		case !aside && col == "origin" && said != s.machine:
			c.differ("binding", s.id, "old_row", "does not say where the record came from")
		case !aside && col == "viewed_at" && said != "" && moment(s.document["viewed_at"]) != moment(said) && moment(s.live["viewed_at"]) != moment(said):
			c.differ("binding", s.id, "old_row", "does not say when it was viewed")
		}
	}
	for _, col := range []string{"state", "name", "cwd"} {
		inDocument, _ := s.document[col].(string)
		kept, aside := s.side.Record["document's "+col]
		if aside && kept != inDocument || !aside && inDocument != cellOf(r, col) {
			c.differ("binding", s.id, "old_row", "does not say what "+col+" the record's document had")
		}
	}
}

// columns compares the columns of a binding that other checks do not look at.
func (c *comparer) columns(s *subject, want map[string]any) {
	for _, col := range []string{"doc", "local_doc", "old_row", "project", "project_url", "feature", "ticket", "server", "mastermind_id"} {
		want[col] = rule(func(any) bool { return true }) // see compareDocuments, compareHistory and compareLabels
	}
	c.row("binding", s.id, s.got, want)
}

// compareFinished compares a binding only the history knew.
func (c *comparer) compareFinished(s *subject, log []oldRow) {
	h := *s.history
	end := cellOf(h, "archived_at")
	if end == "" {
		for _, e := range log {
			if at, ok := moment(e.cell("ts")).(string); ok && (end == "" || at > end) {
				end = at
			}
		}
	}
	end = cmp.Or(end, cellOf(h, "created_at"))
	number := 0
	for _, row := range c.histories[s.id] {
		number = max(number, int(row.cell("number").(int64)))
	}
	for _, e := range log {
		if n, ok := objectOf(cellOf(e, "entry_json"))["round"].(json.Number); ok {
			round, _ := n.Int64()
			number = max(number, int(round))
		}
	}
	c.columns(s, map[string]any{"id": h.cell("id"), "machine": s.machine, "owner": "", "name": h.cell("name"), "state": "done", "round": number,
		"cwd": h.cell("cwd"), "created_at": moment(h.cell("created_at")), "updated_at": moment(end), "finished_at": moment(end),
		"removed_at": moment(end), "link_machine": "", "link_id": ""})
	for _, col := range h.table.cols {
		if _, ok := s.side.History[col]; !ok && cellOf(h, col) != "" {
			c.differ("binding", s.id, "old_row", "does not have the history's "+col)
		}
	}
	said := map[string]any{"round": json.Number(fmt.Sprint(number)), "state": "done", "shape": "writer", "actor": "builder",
		"archived": cellOf(h, "archived_at") != "", "updated_at": moment(end)}
	for col, path := range map[string]string{"name": "name", "cwd": "cwd", "feature": "feature", "ticket": "ticket", "worktree": "worktree",
		"branch": "branch", "base_commit": "base", "tier": "tier", "gate": "gate", "builder_mode": "runner.mode", "server": "runner.server",
		"mastermind_id": "planner_id", "created_at": "created_at"} {
		said[path] = cellOf(h, col)
	}
	said["created_at"] = moment(said["created_at"])
	now := c.newLeaves(s)
	for path, v := range now {
		if want, ok := said[path]; (!ok || !equalValues(v, want)) && !saysNothing(v) && path != "format" {
			c.differ("binding", s.id, path, whatOther)
		}
	}
	for path, want := range said {
		if v, ok := now[path]; (!ok || !equalValues(v, want)) && !saysNothing(want) {
			c.differ("binding", s.id, path, whatOther)
		}
	}
}

// compareHistory holds every column of the history's row to the new row, its
// documents, or old_row.
func (c *comparer) compareHistory(s *subject) {
	h := *s.history
	for col, kept := range s.side.History {
		if h.table.index(col) < 0 || !sameStored(kept, h.cell(col)) {
			c.differ("binding", s.id, "old_row", "has another "+col+" than the history")
		}
	}
	if s.record == nil {
		return
	}
	r := *s.record
	same := map[string]any{"name": r.cell("name"), "cwd": r.cell("cwd"), "created_at": r.cell("created_at"), "final_state": r.cell("state"),
		"archived_at": r.cell("archived_at"), "origin": r.cell("origin"), "writer": r.cell("writer")}
	all := map[string]any{}
	leaves("", s.document, all)
	for col, path := range map[string]string{"mastermind_id": "planner_id", "feature": "feature", "ticket": "ticket", "forked_from_round": "forked_at_round",
		"worktree": "worktree", "branch": "branch", "base_commit": "base", "tier": "tier", "gate": "gate", "builder_mode": "runner.mode", "server": "runner.server"} {
		same[col] = all[path]
		if n, ok := all[path].(json.Number); ok {
			same[col] = n.String()
		}
	}
	if same["builder_mode"] == nil || same["builder_mode"] == "" {
		same["builder_mode"] = "pane"
	}
	for _, col := range h.table.cols {
		if _, ok := s.side.History[col]; ok || cellOf(h, col) == "" && (same[col] == nil || same[col] == "") {
			continue
		}
		if v, ok := same[col]; !ok || v == nil || !sameStored(h.cell(col), v) {
			c.differ("binding", s.id, "old_row", "does not have the history's "+col)
		}
	}
}

// compareLabels compares the columns that say whose work a binding is.
func (c *comparer) compareLabels(s *subject) {
	all := c.newLeaves(s)
	planner, _ := all["planner_id"].(string)
	kind, _ := all["planner.kind"].(string)
	session, _ := all["planner.session_id"].(string)
	text := func(path string) any { v, _ := all[path].(string); return textOrNone(v) }
	want := map[string]any{"feature": text("feature"), "ticket": text("ticket"), "server": text("runner.server"),
		"mastermind_id": textOrNone(cmp.Or(c.bySession[[3]string{s.machine, kind, session}], planner))}
	if s.history != nil {
		if id := c.sessionID[cellOf(*s.history, "mastermind_id")]; id != "" {
			want["mastermind_id"] = id
		}
	}
	want["project"], want["project_url"] = c.projectOfBinding(s)
	if id := s.got.text("project"); id != "" && !c.projects[id] {
		c.differ("project", id, "", "is missing, and binding "+s.id+" names it")
	}
	for col, v := range want {
		if !sameStored(s.got[col], v) {
			c.differ("binding", s.id, col, whatOther)
		}
	}
}

// projectOfBinding is the project a binding must be in: that of the repository its
// record names, else of the history's, else of a server's bare one. A directory of this
// machine alone stands for the repository it is of.
func (c *comparer) projectOfBinding(s *subject) (id, url any) {
	ref, _ := s.document["repo_ref"].(map[string]any)
	if s.history != nil && saysNothing(ref["origin_url"]) && saysNothing(ref["common_dir"]) {
		if r, ok := c.repos[cellOf(*s.history, "repo_id")]; ok {
			return r.id(), textOrNone(r.url)
		}
	}
	repo := repoRow{machine: s.machine}
	repo.url, repo.dir = repositoryNamed(s.document)
	if repo.url == "" && repo.dir == "" {
		return nil, nil
	}
	if repo.url == "" && s.machine == c.old.self {
		repo = c.dirs[repo.dir]
	}
	return repo.id(), textOrNone(repo.url)
}
