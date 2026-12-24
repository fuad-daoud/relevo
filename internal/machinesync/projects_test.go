package machinesync

import (
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

const siteURL, renamedURL = "https://example.com/a/site", "https://example.com/a/site-moved"

func (m *machine) sees(url string) (p db.Project) {
	m.t.Helper()
	m.write(func(t *db.Tx) (err error) {
		p, err = t.ProjectSeen(url, "/"+m.name+"/site", m.now)
		return err
	})
	return p
}

// TestARenamedRemoteIsTheSameEverywhere gives a repository of two machines another remote, on one
// and then on the other, and then the old one back. What a machine has of it goes along each
// time, and the project it left keeps its row on both, as no entry takes one away.
func TestARenamedRemoteIsTheSameEverywhere(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	old := a.sees(siteURL)
	works := func(m *machine, p db.Project) {
		m.bind(m.name, m.name, 1, func(w *db.BindingWrite) { w.Binding.Project, w.Binding.ProjectURL = p.ID, p.OriginURL })
	}
	works(a, old)
	exchange(a, b)
	works(b, b.sees(siteURL))
	exchange(a, b)

	in := func(id, project string) {
		t.Helper()
		equal(a, b)
		for _, m := range []*machine{a, b} {
			row, _, err := m.db.BindingByID(id)
			if m.must(err); row.Project != project {
				t.Errorf("%s has %s in %s, want %s", m.name, id, row.Project, project)
			}
			if rows := dbtest.SharedRows(t, m.db); !slices.ContainsFunc(rows, func(r string) bool { return strings.HasPrefix(r, "project ") && strings.Contains(r, old.ID) }) {
				t.Errorf("%s has no row of the old project", m.name)
			}
		}
	}
	// zen never told of the old project: its row there is the laptop's.
	next := b.sees(renamedURL)
	exchange(a, b)
	in("zen", next.ID)
	in("laptop", old.ID)
	// The new one has a row here by now, and nothing of this machine's in it.
	if got := a.sees(renamedURL); got != next {
		t.Errorf("the laptop's repository is in %+v, want %+v", got, next)
	}
	exchange(a, b)
	in("laptop", next.ID)
	for _, m := range []*machine{a, b} {
		m.sees(siteURL)
	}
	exchange(a, b)
	in("laptop", old.ID)
	in("zen", old.ID)
}

// TestAnAnswerThatTwoMachinesMoveIsOne renames a repository on two machines after its answer was
// taken back. The second one finds that under the new remote already, and leaves it as it is:
// as its own it would stay on that machine alone.
func TestAnAnswerThatTwoMachinesMoveIsOne(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	a.sees(siteURL)
	url := siteURL
	for _, answer := range []db.Consent{db.ConsentYes, db.ConsentUnset} {
		_, err := a.db.SetRepoConsent(db.Repo{OriginURL: &url}, answer, a.now)
		a.must(err)
	}
	exchange(a, b)
	b.sees(siteURL)
	b.sees(renamedURL)
	exchange(a, b)
	a.sees(renamedURL)
	exchange(a, b)
	equal(a, b)
}
