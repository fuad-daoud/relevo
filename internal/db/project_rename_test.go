package db

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	renameOrigin = "01RENAMEORIGIN"
	oldRepoURL   = "https://github.com/o/old_repo"
	newRepoURL   = "https://github.com/o/new_repo"
)

func renameParams() ProjectRenameParams {
	return ProjectRenameParams{
		FromURL: oldRepoURL, ToURL: newRepoURL,
		FromOwnerRepo: "o/old_repo", ToOwnerRepo: "o/new_repo",
	}
}

func renameDB(t *testing.T) *DB {
	t.Helper()
	return directOpen(t, filepath.Join(t.TempDir(), "stores"), Options{Machine: renameOrigin})
}

type renameFixture struct {
	d            *DB
	fromID, toID string
	repointed    []string
}

// seedRenameFixture holds two projects, one per URL, with bindings in the old
// one.
func seedRenameFixture(t *testing.T) renameFixture {
	t.Helper()
	d := renameDB(t)
	f := renameFixture{d: d}
	f.fromID = seeProject(t, d, oldRepoURL, "/main/.git")
	f.toID = seeProject(t, d, newRepoURL, "/static/.git")
	for i, ticket := range []string{"o/old_repo#7", "#8", "o/older#9", "o/oldXrepo#10"} {
		f.repointed = append(f.repointed, f.add(t, fmt.Sprintf("b%d", i), ticket))
	}
	return f
}

// add saves a binding in the old project.
func (f renameFixture) add(t *testing.T, name, ticket string) string {
	t.Helper()
	b := newTestBinding(name, repoSeenAt)
	b.Project, b.ProjectURL, b.Ticket = f.fromID, oldRepoURL, ticket
	return saveBinding(t, f.d, b)
}

func insertChain(t *testing.T, d *DB, name, origin, ticket string) {
	t.Helper()
	if origin != d.Machine() {
		execRaw(t, d, `INSERT INTO chain (id, machine, name, status, phase, step, plan, plans, plan_paths, builder, ticket, created_at, updated_at)
			VALUES (?, ?, ?, 'running', 'p', 's', 1, 1, '[]', 'b', ?, '2026-10-01T00:00:00.000Z', '2026-10-01T00:00:00.000Z')`,
			NewID(), origin, name, ticket)
		return
	}
	inTx(t, d, func(tx *Tx) error {
		return tx.ChainPut(ChainRow{ID: NewID(), Name: name, Status: "running", Phase: "p", Step: "s", Plan: 1, Plans: 1, Builder: "b", Ticket: ticket})
	})
}

// leftEmpty checks that of two projects the old one, which was told of, has its row and its
// remote and nothing else.
func leftEmpty(t *testing.T, d *DB, old string) {
	t.Helper()
	if n := countProjects(t, d); n != 2 {
		t.Errorf("%d projects, want the new one and the row of the old one", n)
	}
	if row := readProject(t, d, old); row.url != oldRepoURL || len(row.dirs) != 0 {
		t.Errorf("the old project = %+v, want it with its remote and no directory", row)
	}
	if n := queryStrings(t, d, `SELECT id FROM binding WHERE project = ? UNION ALL SELECT id FROM chain WHERE project = ?`, old, old); len(n) != 0 {
		t.Errorf("the old project still has %v", n)
	}
}

func TestProjectRenameMergesAndRepointsBindings(t *testing.T) {
	f := seedRenameFixture(t)
	c, err := f.d.ProjectRename(renameParams())
	if err != nil {
		t.Fatalf("ProjectRename: %v", err)
	}
	if c.ReposMerged != 1 || c.ReposRenamed != 0 || c.BindingsRepointed != 4 {
		t.Errorf("counts = %+v, want one merge and four bindings repointed", c)
	}
	leftEmpty(t, f.d, f.fromID)
	for _, id := range f.repointed {
		b, ok, err := f.d.BindingByID(id)
		if err != nil || !ok {
			t.Fatalf("read binding: %v, %v", ok, err)
		}
		if b.Project != f.toID || b.ProjectURL != newRepoURL || b.Machine != renameOrigin {
			t.Errorf("binding %s is in %s %s of %s, want %s %s of %s",
				id, b.Project, b.ProjectURL, b.Machine, f.toID, newRepoURL, renameOrigin)
		}
	}
	if row := readProject(t, f.d, f.toID); strings.Join(row.dirs, ",") != "/main/.git,/static/.git" {
		t.Errorf("merged project's directories = %v, want both checkouts", row.dirs)
	}
}

func TestProjectRenameRenamesWhenTargetRowAbsent(t *testing.T) {
	d := renameDB(t)
	old := seeProject(t, d, oldRepoURL, "/main/.git")
	c, err := d.ProjectRename(renameParams())
	if err != nil {
		t.Fatalf("ProjectRename: %v", err)
	}
	if c.ReposRenamed != 1 || c.ReposMerged != 0 {
		t.Errorf("counts = %+v, want one rename", c)
	}
	leftEmpty(t, d, old)
	if row := readProject(t, d, seeProject(t, d, newRepoURL, "")); strings.Join(row.dirs, ",") != "/main/.git" || row.label != "o/new_repo" {
		t.Errorf("project = %+v, want the checkout under the new URL", row)
	}
}

func TestProjectRenameRewritesTickets(t *testing.T) {
	f := seedRenameFixture(t)
	insertChain(t, f.d, "c1", renameOrigin, "o/old_repo#11")
	insertChain(t, f.d, "c2", renameOrigin, "#12")
	// A sibling repo whose name extends the old one: the "#" in the prefix is
	// what keeps it out of the rewrite.
	insertChain(t, f.d, "c3", renameOrigin, "o/old_repo-site#13")
	c, err := f.d.ProjectRename(renameParams())
	if err != nil {
		t.Fatalf("ProjectRename: %v", err)
	}
	if c.TicketsRewritten != 2 {
		t.Errorf("tickets_rewritten = %d, want 2 (one binding, one chain)", c.TicketsRewritten)
	}
	got := queryStrings(t, f.d, `SELECT ticket FROM binding ORDER BY name`)
	want := []string{"o/new_repo#7", "#8", "o/older#9", "o/oldXrepo#10"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("binding tickets = %v, want %v", got, want)
	}
	got = queryStrings(t, f.d, `SELECT ticket FROM chain ORDER BY name`)
	if strings.Join(got, ",") != "o/new_repo#11,#12,o/old_repo-site#13" {
		t.Errorf("chain tickets = %v", got)
	}
}

func TestProjectRenameLeavesShorthandTickets(t *testing.T) {
	f := seedRenameFixture(t)
	if _, err := f.d.ProjectRename(renameParams()); err != nil {
		t.Fatalf("ProjectRename: %v", err)
	}
	if got := queryStrings(t, f.d, `SELECT ticket FROM binding WHERE name = 'b1'`); got[0] != "#8" {
		t.Errorf("shorthand ticket = %q, want #8", got[0])
	}
}

// TestProjectRenameRewritesSubgroupTickets pins a subgroup rename: the whole
// project path is the ticket prefix, so grp/sub/old#N rewrites to
// grp/sub/new#N in bindings and chains alike.
func TestProjectRenameRewritesSubgroupTickets(t *testing.T) {
	f := seedRenameFixture(t)
	insertChain(t, f.d, "sg1", renameOrigin, "grp/sub/old#6")
	f.add(t, "sg", "grp/sub/old#5")

	p := renameParams()
	p.FromOwnerRepo, p.ToOwnerRepo = "grp/sub/old", "grp/sub/new"
	c, err := f.d.ProjectRename(p)
	if err != nil {
		t.Fatalf("ProjectRename: %v", err)
	}
	if c.TicketsRewritten != 2 {
		t.Errorf("tickets_rewritten = %d, want 2 (one binding, one chain)", c.TicketsRewritten)
	}
	if got := queryStrings(t, f.d, `SELECT ticket FROM binding WHERE name = 'sg'`); len(got) != 1 || got[0] != "grp/sub/new#5" {
		t.Errorf("binding ticket = %v, want grp/sub/new#5", got)
	}
	if got := queryStrings(t, f.d, `SELECT ticket FROM chain WHERE name = 'sg1'`); len(got) != 1 || got[0] != "grp/sub/new#6" {
		t.Errorf("chain ticket = %v, want grp/sub/new#6", got)
	}
}

// TestProjectRenameLeavesKeysAndURLs pins that an issue key and an opaque URL
// carry no owner/repo# prefix: a rename leaves them alone and does not count
// them.
func TestProjectRenameLeavesKeysAndURLs(t *testing.T) {
	f := seedRenameFixture(t)
	insertChain(t, f.d, "k1", renameOrigin, "ENG-42")
	for i, ticket := range []string{"ENG-42", "https://linear.app/team/issue/ENG-123"} {
		f.add(t, fmt.Sprintf("k%d", i), ticket)
	}
	c, err := f.d.ProjectRename(renameParams())
	if err != nil {
		t.Fatalf("ProjectRename: %v", err)
	}
	if c.TicketsRewritten != 1 {
		t.Errorf("tickets_rewritten = %d, want 1 (the fixture's own owner/repo ticket)", c.TicketsRewritten)
	}
	got := queryStrings(t, f.d, `SELECT ticket FROM binding WHERE name IN ('k0','k1') ORDER BY name`)
	want := []string{"ENG-42", "https://linear.app/team/issue/ENG-123"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("binding tickets = %v, want %v", got, want)
	}
	if got := queryStrings(t, f.d, `SELECT ticket FROM chain WHERE name = 'k1'`); len(got) != 1 || got[0] != "ENG-42" {
		t.Errorf("chain ticket = %v, want ENG-42", got)
	}
}

const recordBefore = `{"name":"r1","big":9007199254740993,"unknown":{"a":1.50,"h":"<&>"},"ticket":"o/old_repo#5","repo_ref":{"origin_url":"https://github.com/o/old_repo","common_dir":"/main/.git"},"tail":[1,2]}`
const recordAfter = `{"name":"r1","big":9007199254740993,"unknown":{"a":1.50,"h":"<&>"},"ticket":"o/new_repo#5","repo_ref":{"origin_url":"https://github.com/o/new_repo","common_dir":"/main/.git"},"tail":[1,2]}`

// putDoc saves a binding that has the document doc.
func putDoc(t *testing.T, d *DB, name, doc string) string {
	t.Helper()
	b := newTestBinding(name, repoSeenAt)
	b.Doc, b.Ticket = doc, "o/old_repo#5"
	return saveBinding(t, d, b)
}

func TestProjectRenameRewritesRecordJSON(t *testing.T) {
	f := seedRenameFixture(t)
	id := putDoc(t, f.d, "r1", recordBefore)
	c, err := f.d.ProjectRename(renameParams())
	if err != nil {
		t.Fatalf("ProjectRename: %v", err)
	}
	if c.RecordsRewritten != 2 || c.TicketsRewritten != 2 {
		t.Errorf("counts = %+v, want r1 and the fixture's binding with such a ticket", c)
	}
	b, _, err := f.d.BindingByID(id)
	if err != nil {
		t.Fatalf("BindingByID: %v", err)
	}
	if b.Doc != recordAfter || b.Ticket != "o/new_repo#5" {
		t.Errorf("ticket = %s, doc = %s\nwant %s", b.Ticket, b.Doc, recordAfter)
	}
}

func TestProjectRenameRecordJSONRoundTripKeepsOtherFields(t *testing.T) {
	if out := relabelDoc([]byte(recordBefore), ptr(newRepoURL), nil, ptr("o/new_repo#5")); string(out) != recordAfter {
		t.Errorf("rewrite = %s\nwant %s", out, recordAfter)
	}
	if same := relabelDoc([]byte(`{"big":9007199254740993}`), ptr(newRepoURL), nil, nil); string(same) != `{"big":9007199254740993}` {
		t.Errorf("a document without a repository changed: %s", same)
	}
}

func TestProjectRenameCarriesConsentWhenTargetUnset(t *testing.T) {
	f := seedRenameFixture(t)
	if _, err := f.d.SetRepoConsent(Repo{OriginURL: ptr(oldRepoURL)}, ConsentYes, time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("SetRepoConsent: %v", err)
	}
	if _, err := f.d.ProjectRename(renameParams()); err != nil {
		t.Fatalf("ProjectRename: %v", err)
	}
	got := queryStrings(t, f.d, `SELECT consent || '@' || consent_at FROM project WHERE id = ?`, f.toID)
	if len(got) != 1 || got[0] != "yes@2026-10-02T00:00:00.000Z" {
		t.Errorf("target consent = %v, want yes carried", got)
	}
}

func TestAdoptCwdPrefixMatchesWholeComponents(t *testing.T) {
	prefixes := []string{"/home/f/projects/oldname/"}
	for cwd, want := range map[string]bool{
		"/home/f/projects/oldname":             true,
		"/home/f/projects/oldname/x":           true,
		"/home/f/projects/oldname-plugin-lock": false,
		"/home/f/projects":                     false,
	} {
		if got := cwdUnderAny(cwd, prefixes); got != want {
			t.Errorf("cwdUnderAny(%q) = %v, want %v", cwd, got, want)
		}
	}
}

func TestProjectRenameAdoptsRepolessBindingsUnderPrefix(t *testing.T) {
	f := seedRenameFixture(t)
	for name, cwd := range map[string]string{"in": "/p/oldname/x", "sibling": "/p/oldname-other", "out": "/q"} {
		b := newTestBinding(name, repoSeenAt.Add(time.Hour))
		b.CWD = cwd
		saveBinding(t, f.d, b)
	}
	p := renameParams()
	p.AdoptCWD = []string{"/p/oldname"}
	c, err := f.d.ProjectRename(p)
	if err != nil {
		t.Fatalf("ProjectRename: %v", err)
	}
	if c.BindingsAdopted != 1 {
		t.Errorf("bindings_adopted = %d, want 1", c.BindingsAdopted)
	}
	got := queryStrings(t, f.d, `SELECT name FROM binding WHERE project IS NULL ORDER BY name`)
	if strings.Join(got, ",") != "out,sibling" {
		t.Errorf("still without a project = %v, want out,sibling", got)
	}
}

func TestProjectRenameIsIdempotent(t *testing.T) {
	f := seedRenameFixture(t)
	if _, err := f.d.ProjectRename(renameParams()); err != nil {
		t.Fatalf("first ProjectRename: %v", err)
	}
	before := dumpDB(t, f.d)
	c, err := f.d.ProjectRename(renameParams())
	if err != nil {
		t.Fatalf("second ProjectRename: %v", err)
	}
	if (c != ProjectRenameCounts{From: oldRepoURL, To: newRepoURL}) {
		t.Errorf("second run counts = %+v, want zeros", c)
	}
	if after := dumpDB(t, f.d); after != before {
		t.Errorf("the second run changed the database")
	}
}

func TestProjectRenameRefusesWhenNeitherRowExists(t *testing.T) {
	_, err := renameDB(t).ProjectRename(renameParams())
	if !errors.Is(err, ErrNothingToRename) {
		t.Errorf("err = %v, want ErrNothingToRename", err)
	}
}

func TestProjectRenameLeavesOtherOriginRows(t *testing.T) {
	f := seedRenameFixture(t)
	other := newTestBinding("ob", repoSeenAt)
	other.Project, other.ProjectURL, other.Ticket, other.CWD = f.fromID, oldRepoURL, "o/old_repo#1", "/p/oldname"
	other.Doc = recordBefore
	saveBinding(t, f.d, other)
	execRaw(t, f.d, `UPDATE binding SET machine = 'OTHER' WHERE id = ?`, other.ID)
	insertChain(t, f.d, "oc", "OTHER", "o/old_repo#2")
	before := dumpWhere(t, f.d, "OTHER")
	p := renameParams()
	p.AdoptCWD = []string{"/p/oldname"}
	if _, err := f.d.ProjectRename(p); err != nil {
		t.Fatalf("ProjectRename: %v", err)
	}
	if after := dumpWhere(t, f.d, "OTHER"); after != before {
		t.Errorf("another machine's rows changed:\n%s\n-->\n%s", before, after)
	}
	if row := readProject(t, f.d, f.fromID); row.url != oldRepoURL {
		t.Errorf("the project those rows name = %+v, want it kept", row)
	}
}

func dumpWhere(t *testing.T, d *DB, machine string) string {
	t.Helper()
	var parts []string
	for _, tbl := range []string{"binding", "chain"} {
		parts = append(parts, dumpTable(t, d, tbl, "machine = '"+machine+"'"))
	}
	return strings.Join(parts, "\n")
}

func dumpTable(t *testing.T, d *DB, table, where string) string {
	t.Helper()
	rows, err := d.sqlDB.Query(`SELECT * FROM ` + table + ` WHERE ` + where)
	if err != nil {
		t.Fatalf("dump %s: %v", table, err)
	}
	defer func() { _ = rows.Close() }()
	cols, _ := rows.Columns()
	var lines []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("dump scan: %v", err)
		}
		line := table
		for _, v := range vals {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			line += fmt.Sprintf("|%v", v)
		}
		lines = append(lines, line)
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// dumpDB is every row of every table.
func dumpDB(t *testing.T, d *DB) string {
	t.Helper()
	tables := queryStrings(t, d, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	var parts []string
	for _, tbl := range tables {
		parts = append(parts, dumpTable(t, d, tbl, "1 = 1"))
	}
	return strings.Join(parts, "\n")
}

func TestProjectRenameDryRunWritesNothing(t *testing.T) {
	f := seedRenameFixture(t)
	insertChain(t, f.d, "c1", renameOrigin, "o/old_repo#11")
	putDoc(t, f.d, "r1", recordBefore)
	b := newTestBinding("lonely", repoSeenAt.Add(time.Hour))
	b.CWD = "/p/oldname/x"
	saveBinding(t, f.d, b)
	before := dumpDB(t, f.d)

	p := renameParams()
	p.DryRun = true
	p.AdoptCWD = []string{"/p/oldname"}
	c, err := f.d.ProjectRename(p)
	if err != nil {
		t.Fatalf("ProjectRename: %v", err)
	}
	if !c.DryRun || c.ReposMerged != 1 || c.BindingsRepointed != 4 || c.BindingsAdopted != 1 || c.RecordsRewritten != 2 || c.TicketsRewritten != 3 {
		t.Errorf("dry-run counts = %+v, want the counts an apply would produce", c)
	}
	if after := dumpDB(t, f.d); after != before {
		t.Errorf("a dry run changed the database")
	}
	p.DryRun = false
	applied, err := f.d.ProjectRename(p)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	applied.DryRun = true
	if applied != c {
		t.Errorf("apply counts = %+v, dry-run counts = %+v", applied, c)
	}
}
