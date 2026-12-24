package convert

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/fuad-daoud/relevo/internal/db"
)

// edit is the newest stamp of one key of a synced document.
type edit struct {
	stamp   int64
	machine string
}

// repoRow is an old row of a repository.
type repoRow struct {
	url, dir, machine, seen string
	consent, consentAt      any
}

func (r repoRow) id() string { return db.ProjectID(r.machine, r.url, r.dir) }

// oldRows reads a table whole. Only small tables are read so.
func (c *comparer) oldRows(ctx context.Context, table string) ([]oldRow, error) {
	var out []oldRow
	_, err := c.old.each(ctx, table, func(row oldRow) error { out = append(out, row); return nil })
	return out, err
}

func cellOf(row oldRow, col string) string {
	v := row.cell(col)
	if v == nil {
		return ""
	}
	text, _ := cellString(v)
	return text
}

// readOwn takes in the stamps, the repositories and the sessions, which the rows of
// several tables name.
func (c *comparer) readOwn(ctx context.Context) error {
	c.edits = map[string]edit{}
	note := func(key string, stamp, machine string) error {
		n, err := strconv.ParseInt(stamp, 10, 64)
		if err != nil {
			return fmt.Errorf("the stamp of %s: %w", key, errCompare)
		}
		if machine == "" {
			machine = c.old.self
		}
		if url, ok := strings.CutPrefix(key, "consent/"); ok {
			key = "consent/" + db.ProjectRemote(url)
		}
		if was, ok := c.edits[key]; !ok || n > was.stamp || n == was.stamp && machine > was.machine {
			c.edits[key] = edit{n, machine}
		}
		return nil
	}
	mine, err := c.oldRows(ctx, "config_write_stamp")
	if err != nil {
		return err
	}
	for _, row := range mine {
		if err := note(cellOf(row, "key"), cellOf(row, "stamp"), ""); err != nil {
			return err
		}
	}
	taken, err := c.oldRows(ctx, "shared_applied")
	if err != nil {
		return err
	}
	for _, row := range taken {
		key := cellOf(row, "key")
		if doc := cellOf(row, "doc"); doc != "config" {
			key = doc + "/" + key
		}
		if err := note(key, cellOf(row, "stamp"), cellOf(row, "origin")); err != nil {
			return err
		}
	}
	if err := c.readMachines(ctx); err != nil {
		return err
	}
	for key, e := range c.edits {
		c.edits[key] = edit{e.stamp, c.toldBy(e.machine)}
	}
	c.repos = map[string]repoRow{}
	repos, err := c.oldRows(ctx, "repo")
	if err != nil {
		return err
	}
	for _, row := range repos {
		c.repos[cellOf(row, "id")] = repoRow{url: db.ProjectRemote(cellOf(row, "origin_url")), dir: cellOf(row, "common_dir"), machine: c.old.machineOf(row),
			seen: cellOf(row, "first_seen"), consent: textOrNone(cellOf(row, "mastermind_consent")), consentAt: momentOrNone(row.cell("consent_at"))}
	}
	return nil
}

// readMachines finds who runs bindings of its own. The others are servers, which tell no
// machine of what they made.
func (c *comparer) readMachines(ctx context.Context) error {
	c.tells = map[string]bool{c.old.self: true}
	records, err := c.oldRows(ctx, "binding_record")
	for _, row := range records {
		if cellOf(row, "owner") == "" {
			c.tells[c.old.machineOf(row)] = true
		}
	}
	return err
}

func (c *comparer) toldBy(machine string) string {
	if c.tells[machine] {
		return machine
	}
	return c.old.self
}

// repositoryNamed is what a record says of its repository, without a login.
func repositoryNamed(doc map[string]any) (url, dir string) {
	if ref, ok := doc["repo_ref"].(map[string]any); ok {
		url, _ = ref["origin_url"].(string)
		dir, _ = ref["common_dir"].(string)
		return db.ProjectRemote(url), dir
	}
	if serve, ok := doc["serve"].(map[string]any); ok {
		dir, _ = serve["bare_repo"].(string)
	}
	return "", dir
}

// ownerOfDir is the repository a directory of this machine must be of. Among the old
// rows that have the directory it is the one seen last. Where no row has it, the records
// tell: the newest of those that know a remote, or without any the directory itself.
func ownerOfDir(rows, records []repoRow) repoRow {
	said := rows
	if len(said) == 0 {
		said = slices.DeleteFunc(slices.Clone(records), func(r repoRow) bool { return r.url == "" })
	}
	if len(said) == 0 {
		said = records
	}
	return slices.MaxFunc(said, func(a, b repoRow) int {
		x, y := fmt.Sprint(moment(a.seen)), fmt.Sprint(moment(b.seen))
		return cmp.Or(strings.Compare(x, y), strings.Compare(a.id(), b.id()))
	})
}

// namedInRecords are the repositories the records name, each once for each binding.
func (c *comparer) namedInRecords(ctx context.Context) ([]repoRow, error) {
	records, err := c.oldRows(ctx, "binding_record")
	if err != nil {
		return nil, err
	}
	var out []repoRow
	for _, row := range records {
		url, dir := repositoryNamed(objectOf(cellOf(row, "record_json")))
		if url != "" || dir != "" {
			out = append(out, repoRow{url: url, dir: dir, machine: c.old.machineOf(row), seen: cellOf(row, "created_at")})
		}
	}
	return out, nil
}

// readDirs says whose each directory of this machine is.
func (c *comparer) readDirs(records []repoRow) {
	type words struct{ rows, records []repoRow }
	said := map[string]words{}
	for _, r := range c.repos {
		if r.dir != "" && r.machine == c.old.self {
			w := said[r.dir]
			w.rows = append(w.rows, r)
			said[r.dir] = w
		}
	}
	for _, r := range records {
		if r.dir != "" && r.machine == c.old.self {
			w := said[r.dir]
			w.records = append(w.records, r)
			said[r.dir] = w
		}
	}
	c.dirs = map[string]repoRow{}
	for dir, w := range said {
		c.dirs[dir] = ownerOfDir(w.rows, w.records)
	}
}

func (c *comparer) compareProjects(ctx context.Context) error {
	c.looked["project"] = true
	records, err := c.namedInRecords(ctx)
	if err != nil {
		return err
	}
	c.readDirs(records)
	groups := map[string][]repoRow{}
	for _, r := range c.repos {
		groups[r.id()] = append(groups[r.id()], r)
	}
	// A repository only a binding names has a project too, unless it is no more than a
	// directory that is of another one.
	named := map[string][]repoRow{}
	for _, r := range records {
		if r.url != "" || r.machine != c.old.self || c.dirs[r.dir].id() == r.id() {
			named[r.id()] = append(named[r.id()], r)
		}
	}
	for id, group := range named {
		if len(groups[id]) == 0 {
			groups[id] = group
		}
	}
	for key := range c.edits {
		url, ok := strings.CutPrefix(key, "consent/")
		if r := (repoRow{url: url}); ok && len(groups[r.id()]) == 0 {
			groups[r.id()] = []repoRow{r}
		}
	}
	rows, err := query(ctx, c.shared, `SELECT * FROM project`)
	if err != nil {
		return err
	}
	c.projects = map[string]bool{}
	for _, got := range rows {
		id := got.text("id")
		c.projects[id] = true
		group := groups[id]
		if len(group) == 0 {
			c.differ("project", id, "", whatExtra)
			continue
		}
		if group[0].machine == "" {
			got["first_seen"] = yearOne // nothing old says when a repository was seen of which only an answer is left
		}
		c.row("project", id, got, c.projectOf(id, group))
	}
	for id, group := range groups {
		switch {
		case c.projects[id]:
		case group[0].machine == "":
			c.differ("project", group[0].url, "", "the stamp of an answer taken back is missing")
		default:
			c.differ("project", id, "", whatMissing)
		}
	}
	want := expected{}
	for dir, r := range c.dirs {
		want[dir] = map[string]any{"common_dir": dir, "project_id": r.id()}
	}
	return c.table(ctx, c.shared, "project_dir", []string{"common_dir"}, want)
}

// projectOf is the one row of several old ones with one URL.
func (c *comparer) projectOf(id string, group []repoRow) map[string]any {
	seen, _ := moment(group[0].seen).(string)
	// Two machines may have answered. This one's own answer stands, then the newest.
	answered := slices.Clone(group)
	slices.SortStableFunc(answered, func(a, b repoRow) int {
		if own := a.machine == c.old.self; own != (b.machine == c.old.self) {
			if own {
				return -1
			}
			return 1
		}
		x, _ := a.consentAt.(string)
		y, _ := b.consentAt.(string)
		return strings.Compare(y, x)
	})
	for _, r := range group {
		if at, ok := moment(r.seen).(string); !ok || at < seen {
			seen = at
		}
	}
	first := answered[0]
	alike := func(of func(repoRow) any) rule {
		// Rows of equal standing may come in any order.
		return func(got any) bool {
			for _, r := range answered {
				if (r.machine == c.old.self) == (first.machine == c.old.self) && r.consentAt == first.consentAt && sameStored(got, of(r)) {
					return true
				}
			}
			return false
		}
	}
	want := map[string]any{"id": id, "origin_url": textOrNone(first.url), "label": db.ProjectLabel(first.url, first.dir), "first_seen": seen,
		"consent": alike(func(r repoRow) any { return r.consent }), "consent_at": first.consentAt,
		"machine": alike(func(r repoRow) any {
			if first.url == "" {
				return r.machine
			}
			return c.toldBy(r.machine)
		}), "stamp": 0}
	if e, ok := c.edits["consent/"+first.url]; ok && first.url != "" {
		want["machine"], want["stamp"] = e.machine, e.stamp
	}
	return want
}

// compareSessions takes the rows of one session, of which the old version could have
// two, as one.
func (c *comparer) compareSessions(ctx context.Context) error {
	c.sessionID, c.bySession = map[string]string{}, map[[3]string]string{}
	rows, err := c.oldRows(ctx, "mastermind")
	if err != nil {
		return err
	}
	groups := map[[3]string][]oldRow{}
	for _, row := range rows {
		k := [3]string{storedAs(c.old.machineOf(row)), storedAs(cellOf(row, "harness_kind")), storedAs(cellOf(row, "session_id"))}
		groups[k] = append(groups[k], row)
	}
	found, err := query(ctx, c.shared, `SELECT * FROM session`)
	if err != nil {
		return err
	}
	c.looked["session"] = true
	for _, got := range found {
		k := [3]string{got.text("machine"), got.text("harness_kind"), got.text("session_id")}
		group := groups[k]
		delete(groups, k)
		if len(group) == 0 {
			c.differ("session", got.text("id"), "", whatExtra)
			continue
		}
		var ids, locators []string
		first, last := yearOne, yearOne
		for i, row := range group {
			id := cellOf(row, "id")
			ids, locators = append(ids, id), append(locators, cellOf(row, "transcript_locator"))
			c.sessionID[id] = got.text("id")
			a, _ := moment(row.cell("first_seen")).(string)
			z, _ := moment(row.cell("last_seen")).(string)
			if i == 0 || a < first {
				first = a
			}
			last = max(last, z)
		}
		c.bySession[k] = got.text("id")
		oneOf := func(all []string) rule {
			return func(v any) bool {
				text, _ := v.(string)
				// An empty one may stand only where no row has another.
				return slices.ContainsFunc(all, func(s string) bool { return sameStored(text, s) }) &&
					(text != "" || !slices.ContainsFunc(all, func(s string) bool { return s != "" }))
			}
		}
		c.row("session", got.text("id"), got, map[string]any{"id": oneOf(ids), "machine": k[0], "harness_kind": k[1], "session_id": k[2],
			"transcript_locator": oneOf(locators), "first_seen": first, "last_seen": last})
	}
	for k := range groups {
		c.differ("session", strings.Join(k[:], " "), "", whatMissing)
	}
	return nil
}

func (c *comparer) compareInstallations(ctx context.Context) error {
	rows, err := c.oldRows(ctx, "installation")
	if err != nil {
		return err
	}
	want := expected{}
	for _, row := range rows {
		c.dropped["times a machine was last seen, which nothing reads"]++
		c.add(want, "machine", cellOf(row, "id"), map[string]any{"id": row.cell("id"), "name": row.cell("label"),
			"first_seen": moment(row.cell("first_seen")), "public_key": "", "introduced_by": nil, "removed_at": nil})
	}
	return c.table(ctx, c.shared, "machine", []string{"id"}, want)
}

// compareLists holds the lists of changes to be empty: this machine's is opened on stores
// that were compared, and nothing the old databases held is in one. So are the rows of the
// processes relevo started: none runs while the stores are made.
func (c *comparer) compareLists(ctx context.Context) error {
	if err := c.table(ctx, c.private, "runner", []string{"binding_id", "part", "round"}, expected{}); err != nil {
		return err
	}
	if err := c.table(ctx, c.shared, "list", []string{"id"}, expected{}); err != nil {
		return err
	}
	return c.table(ctx, c.shared, "entry", []string{"list", "number"}, expected{})
}
