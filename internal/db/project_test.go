package db

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

var repoSeenAt = time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)

const (
	repoDir = "/home/x/site/.git"
	repoURL = "https://github.com/o/site"
	oldURL  = "https://github.com/o/old"
)

// projectRow is one row of the project table as the tests read it back.
type projectRow struct {
	url, label string
	dirs       []string
}

func readProject(t *testing.T, d *DB, id string) projectRow {
	t.Helper()
	var row projectRow
	if err := d.sqlDB.QueryRow(`SELECT origin_url, label FROM project WHERE id = ?`, id).Scan(orEmpty{&row.url}, &row.label); err != nil {
		t.Fatalf("read project %s: %v", id, err)
	}
	row.dirs = queryStrings(t, d, `SELECT common_dir FROM project_dir WHERE project_id = ? ORDER BY common_dir`, id)
	return row
}

func countProjects(t *testing.T, d *DB) int {
	t.Helper()
	var n int
	if err := d.sqlDB.QueryRow(`SELECT count(*) FROM project`).Scan(&n); err != nil {
		t.Fatalf("count projects: %v", err)
	}
	return n
}

// TestAProjectIsFoundByEitherKey pins that a repository is one project however it is
// named: by its remote, by its directory, or by both, whichever came first.
func TestAProjectIsFoundByEitherKey(t *testing.T) {
	type key struct{ url, dir string }
	for name, seen := range map[string][]key{
		"its remote twice":              {{url: repoURL}, {url: repoURL}},
		"its directory twice":           {{dir: repoDir}, {dir: repoDir}},
		"its remote, then both":         {{url: repoURL}, {repoURL, repoDir}},
		"its directory, then both":      {{dir: repoDir}, {repoURL, repoDir}},
		"both, then its remote":         {{repoURL, repoDir}, {url: repoURL}},
		"both, then its directory":      {{repoURL, repoDir}, {dir: repoDir}},
		"its remote alone, then, after": {{url: repoURL}, {dir: repoDir}, {repoURL, repoDir}},
	} {
		t.Run(name, func(t *testing.T) {
			d := openTestDB(t)
			var last string
			for _, k := range seen {
				last = seeProject(t, d, k.url, k.dir)
			}
			if n := countProjects(t, d); n != 1 {
				t.Fatalf("%d projects, want 1", n)
			}
			row := readProject(t, d, last)
			if hasURL := seen[0].url != "" || seen[len(seen)-1].url != ""; hasURL && row.url != repoURL {
				t.Errorf("origin_url = %q, want %q", row.url, repoURL)
			}
			if len(row.dirs) > 0 && row.dirs[0] != repoDir {
				t.Errorf("directories = %v, want %s", row.dirs, repoDir)
			}
		})
	}
}

// TestAProjectTakesItsBindingsAlong pins what a first or a renamed remote does to what
// the repository had: its bindings, their rounds and its chains are in the project it
// has now, and the one it was is gone.
func TestAProjectTakesItsBindingsAlong(t *testing.T) {
	for name, before := range map[string]string{"a first remote": "", "a renamed remote": oldURL} {
		t.Run(name, func(t *testing.T) {
			d := openTestDB(t)
			b := newTestBinding("site-plan", repoSeenAt)
			b.Project, b.ProjectURL = seeProject(t, d, before, repoDir), before
			saveBinding(t, d, b)
			saveRounds(t, d, newTestRound(b.ID, 1, OutcomeOpen))

			id := seeProject(t, d, repoURL, repoDir)
			if n := countProjects(t, d); n != 1 {
				t.Errorf("%d projects, want 1", n)
			}
			if row := readProject(t, d, id); row.url != repoURL || row.label != "o/site" || len(row.dirs) != 1 || row.dirs[0] != repoDir {
				t.Errorf("project = %+v, want %s in %s", row, repoURL, repoDir)
			}
			for _, table := range []string{"binding", "round"} {
				got := queryStrings(t, d, `SELECT project || ' ' || project_url FROM `+table)
				if len(got) != 1 || got[0] != id+" "+repoURL {
					t.Errorf("%s is in %v, want %s %s", table, got, id, repoURL)
				}
			}
		})
	}
}

// TestADirectoryThatMovesToAKnownProject pins that a checkout whose remote now names a
// project that was there before joins it, and what is left behind stays as it was: the
// old remote may be another repository's still.
func TestADirectoryThatMovesToAKnownProject(t *testing.T) {
	d := openTestDB(t)
	left := seeProject(t, d, oldURL, repoDir)
	known := seeProject(t, d, repoURL, "/other/.git")

	if got := seeProject(t, d, repoURL, repoDir); got != known {
		t.Errorf("project = %s, want the one of the remote %s", got, known)
	}
	if row := readProject(t, d, left); row.url != oldURL || len(row.dirs) != 0 {
		t.Errorf("the old project = %+v, want it with its remote and no directory", row)
	}
	if row := readProject(t, d, known); len(row.dirs) != 2 {
		t.Errorf("directories = %v, want both", row.dirs)
	}
}

// TestOneOfTwoClonesGetsAnotherRemote pins a fork: a second clone of a repository is pointed
// at a URL of its own, by a bind or by an answer given there. What the project had, and its
// answer, stay with the clone that still has the old remote, however often either is seen,
// and the fork begins with nothing of it.
func TestOneOfTwoClonesGetsAnotherRemote(t *testing.T) {
	const forkURL, forkDir = "https://github.com/me/site", "/home/x/fork/.git"
	at := func(url, dir string) Repo { return Repo{OriginURL: &url, CommonDir: &dir} }
	for name, see := range map[string]func(*testing.T, *DB) string{
		"by a bind": func(t *testing.T, d *DB) string { return seeProject(t, d, forkURL, forkDir) },
		"by an answer": func(t *testing.T, d *DB) string {
			id, err := d.SetRepoConsent(at(forkURL, forkDir), ConsentNo, repoSeenAt)
			if err != nil {
				t.Fatalf("SetRepoConsent: %v", err)
			}
			return id
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := openTestDB(t)
			first := seeProject(t, d, repoURL, repoDir)
			if second := seeProject(t, d, repoURL, forkDir); second != first {
				t.Fatalf("two clones are the projects %s and %s", first, second)
			}
			if _, err := d.SetRepoConsent(at(repoURL, repoDir), ConsentYes, repoSeenAt); err != nil {
				t.Fatalf("SetRepoConsent: %v", err)
			}
			b := newTestBinding("site-plan", repoSeenAt)
			b.Project, b.ProjectURL = first, repoURL
			saveBinding(t, d, b)
			saveRounds(t, d, newTestRound(b.ID, 1, OutcomeOpen))

			fork := see(t, d)
			if fork == first {
				t.Fatal("the fork is the project it came from")
			}
			for range 2 {
				for _, table := range []string{"binding", "round"} {
					got := queryStrings(t, d, `SELECT project || ' ' || project_url FROM `+table)
					if len(got) != 1 || got[0] != first+" "+repoURL {
						t.Errorf("%s is in %v, want %s %s", table, got, first, repoURL)
					}
				}
				for id, dir := range map[string]string{first: repoDir, fork: forkDir} {
					if row := readProject(t, d, id); len(row.dirs) != 1 || row.dirs[0] != dir {
						t.Errorf("project %s = %+v, want it in %s alone", id, row, dir)
					}
				}
				if got, err := d.RepoConsent(at(repoURL, repoDir)); err != nil || got != ConsentYes {
					t.Errorf("the answer of the first clone = %q, %v, want it kept", got, err)
				}
				if got, err := d.RepoConsent(at(forkURL, forkDir)); err != nil || got == ConsentYes {
					t.Errorf("the answer of the fork = %q, %v, want none of the first clone's", got, err)
				}
				if again := seeProject(t, d, repoURL, repoDir); again != first {
					t.Errorf("the first clone is the project %s now, want %s", again, first)
				}
				seeProject(t, d, forkURL, forkDir)
			}
		})
	}
}

func TestAProjectNeedsAKey(t *testing.T) {
	d := openTestDB(t)
	err := d.Tx(func(tx *Tx) error { _, err := tx.ProjectSeen("", "", repoSeenAt); return err })
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("err = %v, want ErrInvalid", err)
	}
	if n := countProjects(t, d); n != 0 {
		t.Errorf("%d projects, want none", n)
	}
}

// TestAProjectIsTheSameOnEveryMachine pins what lets two machines' rows meet: a remote
// gives the same id everywhere, and a repository without one is of one machine only.
func TestAProjectIsTheSameOnEveryMachine(t *testing.T) {
	a, b := openTwoMachines(t, filepath.Join(t.TempDir(), "stores"))
	if x, y := seeProject(t, a, repoURL, repoDir), seeProject(t, b, repoURL, "/elsewhere/.git"); x != y {
		t.Errorf("one remote is project %s and %s", x, y)
	}
	if x, y := seeProject(t, a, "", "/local/.git"), seeProject(t, b, "", "/local2/.git"); x == y {
		t.Errorf("two repositories without a remote are one project %s", x)
	}
	if projectID("m1", "", repoDir) == projectID("m2", "", repoDir) {
		t.Error("a directory is the same project on two machines")
	}
}

// TestAnotherMachinesRowsKeepTheirProject pins that a remote renamed here changes no
// row another machine writes, and keeps the project such a row names.
func TestAnotherMachinesRowsKeepTheirProject(t *testing.T) {
	a, b := openTwoMachines(t, filepath.Join(t.TempDir(), "stores"))
	left := seeProject(t, a, oldURL, repoDir)
	theirs := newTestBinding("theirs", repoSeenAt)
	theirs.Project, theirs.ProjectURL = left, oldURL
	saveBinding(t, b, theirs)

	seeProject(t, a, repoURL, repoDir)
	if got, _, err := a.BindingByID(theirs.ID); err != nil || got.Project != left || got.ProjectURL != oldURL {
		t.Errorf("another machine's binding is in %s %s (%v), want %s %s", got.Project, got.ProjectURL, err, left, oldURL)
	}
	if row := readProject(t, a, left); row.url != oldURL {
		t.Errorf("the project it names = %+v, want it kept", row)
	}
}

func TestProjectLabel(t *testing.T) {
	for _, c := range []struct{ url, dir, want string }{
		{"https://github.com/o/site", "/x/y/.git", "o/site"},
		{"https://gitlab.com/grp/sub/proj", "", "grp/sub/proj"},
		{"https://example.test", "", "https://example.test"},
		{"not a url", "", "not a url"},
		{"", "/home/x/site/.git", "site"},
		{"", "/srv/repos/site.git", "site"},
	} {
		if got := projectLabel(c.url, c.dir); got != c.want {
			t.Errorf("projectLabel(%q, %q) = %q, want %q", c.url, c.dir, got, c.want)
		}
	}
}

func execRaw(t *testing.T, d *DB, query string, args ...any) {
	t.Helper()
	if _, err := d.sqlDB.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func queryStrings(t *testing.T, d *DB, query string, args ...any) []string {
	t.Helper()
	rows, err := d.sqlDB.Query(query, args...)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s sql.Null[string]
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, s.V)
	}
	return out
}
