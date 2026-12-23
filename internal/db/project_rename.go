package db

// The repair for a renamed remote: it moves the old URL's project to the new one, and
// rewrites the tickets and documents that still name the old owner/repo. Reading and
// writing are separate phases so a dry run is the plan alone and cannot reach a write.

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// ErrNothingToRename reports that neither URL names a project, which is a typo far more
// often than a repaired state.
var ErrNothingToRename = errors.New("no project holds either URL")

// ProjectRenameParams names the repair. The URLs and the owner/repo paths derived
// from them are normalised by the caller; an empty path turns the ticket pass
// off.
type ProjectRenameParams struct {
	FromURL, ToURL             string
	FromOwnerRepo, ToOwnerRepo string
	AdoptCWD                   []string
	DryRun                     bool
}

// ProjectRenameCounts is what the repair changed, or in a dry run what it would.
type ProjectRenameCounts struct {
	DryRun            bool   `json:"dry_run"`
	From              string `json:"from"`
	To                string `json:"to"`
	ReposMerged       int    `json:"repos_merged"`
	ReposRenamed      int    `json:"repos_renamed"`
	BindingsRepointed int    `json:"bindings_repointed"`
	TicketsRewritten  int    `json:"tickets_rewritten"`
	BindingsAdopted   int    `json:"bindings_adopted"`
	RecordsRewritten  int    `json:"records_rewritten"`
}

type renamePlan struct {
	counts   ProjectRenameCounts
	from, to Project
	bindings []relabelled
	chains   []relabelled
}

// relabelled is one row a rename changes. A nil ticket stays, and moves is whether its
// project becomes the new one.
type relabelled struct {
	id     string
	moves  bool
	ticket *string
}

func (d *DB) ProjectRename(p ProjectRenameParams) (counts ProjectRenameCounts, err error) {
	err = d.Tx(func(t *Tx) error {
		counts, err = t.ProjectRename(p)
		return err
	})
	return counts, err
}

// ProjectRename plans the whole repair from reads, then applies it only when the
// params are not a dry run.
func (t *Tx) ProjectRename(p ProjectRenameParams) (ProjectRenameCounts, error) {
	plan, err := t.planRename(p)
	if err != nil {
		return ProjectRenameCounts{}, err
	}
	if p.DryRun {
		return plan.counts, nil
	}
	if err := t.applyRename(plan); err != nil {
		return ProjectRenameCounts{}, err
	}
	return plan.counts, nil
}

func (t *Tx) planRename(p ProjectRenameParams) (renamePlan, error) {
	p.FromURL, p.ToURL = ProjectRemote(p.FromURL), ProjectRemote(p.ToURL)
	pl := renamePlan{counts: ProjectRenameCounts{DryRun: p.DryRun, From: p.FromURL, To: p.ToURL}}
	var err error
	if pl.from, err = t.projectOfURL(p.FromURL); err != nil {
		return pl, err
	}
	if pl.to, err = t.projectOfURL(p.ToURL); err != nil {
		return pl, err
	}
	switch {
	case pl.from.ID == "" && pl.to.ID == "":
		return pl, fmt.Errorf("db: rename %s -> %s: %w", p.FromURL, p.ToURL, ErrNothingToRename)
	case pl.from.ID != "" && pl.to.ID != "":
		if pl.counts.ReposMerged, err = t.leftToMove(pl.from, pl.to); err != nil {
			return pl, err
		}
	case pl.from.ID != "":
		pl.counts.ReposRenamed = 1
	}
	pl.to = Project{ID: ProjectID(t.machine, p.ToURL, ""), OriginURL: p.ToURL}
	if err := t.planBindings(p, &pl); err != nil {
		return pl, err
	}
	return pl, t.planChains(p, &pl)
}

// leftToMove returns 1 when a project has anything that would go to another one, and 0 for one
// that a rename emptied before. Its row stays once it was told of.
func (t *Tx) leftToMove(from, to Project) (int, error) {
	used, err := t.projectUsed(from.ID)
	if err != nil {
		return 0, err
	}
	answer, err := t.answerMoves(from, to)
	if err != nil || !used && !answer {
		return 0, err
	}
	return 1, nil
}

type renameCandidate struct{ id, project, ticket, cwd, doc, url string }

func (t *Tx) planBindings(p ProjectRenameParams, pl *renamePlan) error {
	rows, err := t.conn.QueryContext(t.ctx, `SELECT id, project, ticket, cwd, doc, json_extract(doc, '$.repo_ref.origin_url')
		FROM binding WHERE `+machineScope, t.machine)
	if err != nil {
		return fmt.Errorf("db: rename: bindings: %w", mapBusy(err))
	}
	all, err := collectRows(rows, func(s rowScanner) (renameCandidate, error) {
		var c renameCandidate
		err := s.Scan(&c.id, orEmpty{&c.project}, orEmpty{&c.ticket}, &c.cwd, &c.doc, orEmpty{&c.url})
		return c, err
	})
	if err != nil {
		return fmt.Errorf("db: rename: bindings: %w", mapBusy(err))
	}
	for _, c := range all {
		named := pl.from.ID != "" && c.project == pl.from.ID
		adopted := c.project == "" && cwdUnderAny(c.cwd, p.AdoptCWD)
		w := relabelled{id: c.id, moves: named || adopted || ProjectRemote(c.url) == p.FromURL, ticket: renamedTicket(p, c.ticket)}
		if !w.moves && w.ticket == nil {
			continue
		}
		if named && pl.counts.ReposMerged > 0 {
			pl.counts.BindingsRepointed++
		}
		if adopted {
			pl.counts.BindingsAdopted++
		}
		if w.ticket != nil {
			pl.counts.TicketsRewritten++
		}
		if string(relabelDoc([]byte(c.doc), w.url(pl.to), nil, w.ticket)) != c.doc {
			pl.counts.RecordsRewritten++
		}
		pl.bindings = append(pl.bindings, w)
	}
	return nil
}

func (w relabelled) url(to Project) *string {
	if !w.moves {
		return nil
	}
	return &to.OriginURL
}

func (t *Tx) planChains(p ProjectRenameParams, pl *renamePlan) error {
	rows, err := t.conn.QueryContext(t.ctx, `SELECT id, ticket FROM chain WHERE `+machineScope, t.machine)
	if err != nil {
		return fmt.Errorf("db: rename: chains: %w", mapBusy(err))
	}
	all, err := collectRows(rows, func(s rowScanner) (w relabelled, err error) {
		var ticket string
		err = s.Scan(&w.id, orEmpty{&ticket})
		w.ticket = renamedTicket(p, ticket)
		return w, err
	})
	if err != nil {
		return fmt.Errorf("db: rename: chains: %w", mapBusy(err))
	}
	for _, w := range all {
		if w.ticket != nil {
			pl.counts.TicketsRewritten++
			pl.chains = append(pl.chains, w)
		}
	}
	return nil
}

// renamedTicket is a ticket that names the old owner/repo with the new one in its
// place, and nil for any other. The "#" keeps out a repository whose name only begins
// like the old one.
func renamedTicket(p ProjectRenameParams, ticket string) *string {
	if p.FromOwnerRepo == "" || p.ToOwnerRepo == "" || p.FromOwnerRepo == p.ToOwnerRepo {
		return nil
	}
	number, ok := strings.CutPrefix(ticket, p.FromOwnerRepo+"#")
	if !ok {
		return nil
	}
	next := p.ToOwnerRepo + "#" + number
	return &next
}

// cwdUnderAny reports whether cwd is one of the prefixes or beneath one, by
// whole path components: /a/oldname matches /a/oldname/x and not /a/oldname-plugin.
func cwdUnderAny(cwd string, prefixes []string) bool {
	for _, prefix := range prefixes {
		prefix = strings.TrimRight(filepath.Clean(prefix), string(filepath.Separator))
		if cwd == prefix || strings.HasPrefix(cwd, prefix+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// applyRename is the only place the repair writes.
func (t *Tx) applyRename(pl renamePlan) error {
	if err := t.projectMake(pl.to, "", time.Time{}); err != nil {
		return err
	}
	for _, w := range pl.bindings {
		var project *string
		if w.moves {
			project = &pl.to.ID
		}
		if err := t.BindingRelabel(w.id, project, w.url(pl.to), nil, w.ticket); err != nil {
			return err
		}
	}
	for _, w := range pl.chains {
		if err := t.touchChain(w.id); err != nil {
			return err
		}
		if _, err := t.exec(`UPDATE chain SET ticket = ? WHERE id = ?`, *w.ticket, w.id); err != nil {
			return fmt.Errorf("db: rename: chain %s: %w", w.id, mapBusy(err))
		}
	}
	if pl.from.ID == "" {
		return nil
	}
	return t.projectMove(pl.from, pl.to)
}
