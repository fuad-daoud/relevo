package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/hlc"
)

// Project is one repository. OriginURL is empty for one that has no remote.
type Project struct {
	ID        string
	OriginURL string
}

// ProjectID is the same on every machine for a repository that has a remote. One that
// has none exists on one machine only, so its id is made from its place there.
func ProjectID(machine, url, commonDir string) string {
	from := "url\x00" + url
	if url == "" {
		from = "dir\x00" + machine + "\x00" + commonDir
	}
	sum := sha256.Sum256([]byte(from))
	return "p_" + hex.EncodeToString(sum[:])[:26]
}

// ProjectLabel is the short name a project is shown by: the path of its URL, or the
// name of its directory.
func ProjectLabel(url, commonDir string) string {
	if url == "" {
		dir := filepath.Clean(commonDir)
		if filepath.Base(dir) == ".git" {
			dir = filepath.Dir(dir)
		}
		return strings.TrimSuffix(filepath.Base(dir), ".git")
	}
	if _, rest, ok := strings.Cut(url, "://"); ok {
		if _, path, ok := strings.Cut(rest, "/"); ok && strings.Trim(path, "/") != "" {
			return strings.Trim(path, "/")
		}
	}
	return url
}

// ProjectSeen returns the project of a repository with this remote and this common
// directory, either of which may be empty, and makes it if there is none.
//
// A directory this machine knows may have another remote than before. It is its first
// one, or the old one was renamed, and when the project of the new URL is news too,
// everything of the old project moves to it. But where this machine has another clone of
// the old project, the new remote may as well be a fork, and the history is that clone's
// too: then the directory alone changes its project, and a rename is for ProjectRename.
// A directory whose remote is gone is still the project it was.
func (t *Tx) ProjectSeen(url, commonDir string, at time.Time) (Project, error) {
	if url == "" && commonDir == "" {
		return Project{}, fmt.Errorf("db: project: a URL or a directory is required: %w", ErrInvalid)
	}
	was, err := t.projectOfDir(commonDir)
	if err != nil {
		return Project{}, err
	}
	if url == "" && was.ID != "" {
		return was, nil
	}
	p := Project{ID: ProjectID(t.machine, url, commonDir), OriginURL: url}
	made, err := t.projectMake(p, commonDir, at)
	if err != nil {
		return Project{}, err
	}
	if was.ID != "" && was.ID != p.ID && (made || was.OriginURL == "") {
		shared, err := t.projectHasOtherDir(was, commonDir)
		if err != nil {
			return Project{}, err
		}
		if !shared {
			if err := t.projectMove(was, p); err != nil {
				return Project{}, err
			}
		}
	}
	if commonDir == "" || was.ID == p.ID {
		return p, nil
	}
	if _, err := t.exec(`INSERT INTO project_dir (common_dir, project_id) VALUES (?, ?)
		ON CONFLICT (common_dir) DO UPDATE SET project_id = excluded.project_id`, commonDir, p.ID); err != nil {
		return Project{}, fmt.Errorf("db: project of %s: %w", commonDir, mapBusy(err))
	}
	return p, nil
}

// projectMake gives a project a row and reports whether it had none.
func (t *Tx) projectMake(p Project, commonDir string, at time.Time) (bool, error) {
	if at.IsZero() {
		at = time.Now()
	}
	if err := t.touchProject(p.ID); err != nil {
		return false, err
	}
	res, err := t.exec(`INSERT INTO project (id, origin_url, label, first_seen, machine) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (id) DO NOTHING`,
		p.ID, nullIfEmpty(p.OriginURL), ProjectLabel(p.OriginURL, commonDir), formatTime(at), t.machine)
	if err != nil {
		return false, fmt.Errorf("db: project %s: %w", p.ID, mapBusy(err))
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("db: project %s: %w", p.ID, err)
	}
	return n > 0, nil
}

// projectOfDir is the project a directory of this machine belongs to, the zero value
// for one relevo has not seen.
func (t *Tx) projectOfDir(commonDir string) (Project, error) {
	return t.findProject(`id = (SELECT project_id FROM project_dir WHERE common_dir = ?)`, commonDir)
}

func (t *Tx) projectHasOtherDir(p Project, commonDir string) (has bool, err error) {
	if err := t.queryRow(`SELECT EXISTS (SELECT 1 FROM project_dir WHERE project_id = ? AND common_dir <> ?)`,
		p.ID, commonDir).Scan(&has); err != nil {
		return false, fmt.Errorf("db: clones of project %s: %w", p.ID, mapBusy(err))
	}
	return has, nil
}

// projectOfURL is the project with this remote, the zero value when there is none.
func (t *Tx) projectOfURL(url string) (Project, error) {
	return t.findProject(`origin_url = ?`, url)
}

func (t *Tx) findProject(where string, arg string) (Project, error) {
	var p Project
	err := t.queryRow(`SELECT id, origin_url FROM project WHERE `+where, arg).Scan(&p.ID, orEmpty{&p.OriginURL})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Project{}, fmt.Errorf("db: project of %s: %w", arg, mapBusy(err))
	}
	return p, nil
}

// projectMove gives a project's directories, its answer, and what this machine wrote of
// it to another one, and forgets it unless another machine still names it.
//
// The moved answer keeps its stamp and becomes this machine's, which is the one that
// tells of it under the new project.
func (t *Tx) projectMove(from, to Project) error {
	if err := t.touchProject(to.ID); err != nil {
		return err
	}
	if err := t.touchRowsOf("binding", from.ID, func(id string) error { _, err := t.touchBinding(id); return err }); err != nil {
		return err
	}
	if err := t.touchRowsOf("chain", from.ID, t.touchChain); err != nil {
		return err
	}
	answers, err := t.answerMoves(from, to)
	if err != nil {
		return err
	}
	for _, w := range []struct {
		what, stmt string
		args       []any
	}{
		{"answer", `UPDATE project SET (consent, consent_at, stamp, machine) = (was.consent, was.consent_at, was.stamp, ?4)
			FROM project AS was WHERE project.id = ?1 AND was.id = ?2 AND ?3`, []any{to.ID, from.ID, answers, t.machine}},
		{"directories", `UPDATE project_dir SET project_id = ?1 WHERE project_id = ?2`, []any{to.ID, from.ID}},
		{"bindings", `UPDATE binding SET project = ?1, project_url = ?3 WHERE project = ?2 AND machine = ?4`,
			[]any{to.ID, from.ID, nullIfEmpty(to.OriginURL), t.machine}},
		{"rounds", `UPDATE round SET project = ?1, project_url = ?3 WHERE project = ?2 AND machine = ?4`,
			[]any{to.ID, from.ID, nullIfEmpty(to.OriginURL), t.machine}},
		{"chains", `UPDATE chain SET project = ?1 WHERE project = ?2 AND machine = ?3`, []any{to.ID, from.ID, t.machine}},
		{"row", `DELETE FROM project WHERE id = ?1 AND NOT EXISTS (SELECT 1 FROM binding WHERE project = ?1)
			AND NOT EXISTS (SELECT 1 FROM chain WHERE project = ?1)`, []any{from.ID}},
	} {
		if _, err := t.exec(w.stmt, w.args...); err != nil {
			return fmt.Errorf("db: move project %s to %s: %s: %w", from.ID, to.ID, w.what, mapBusy(err))
		}
	}
	return t.stampAnswer(to)
}

// stampAnswer dates an answer that was given while the repository had no remote. Such an
// answer has no stamp, since no other machine could name the repository, and without one
// every other answer would win over it. Its stamp is of the time it was given: one of now
// would win over a newer answer from another machine.
func (t *Tx) stampAnswer(p Project) error {
	if p.OriginURL == "" {
		return nil
	}
	row, err := t.projectFacts(p.ID)
	if err != nil || row == nil || row.consent == "" || row.stamp != 0 {
		return err
	}
	given, err := parseTime(row.consentAt)
	if err != nil {
		return nil // an answer of an unknown time: nothing says which other one is newer
	}
	stamp := hlc.At(given)
	if err := hlc.Observe(t.Clock(), stamp); err != nil {
		return fmt.Errorf("db: stamp the answer of %s: %w", p.ID, err)
	}
	if _, err := t.exec(`UPDATE project SET stamp = ?, machine = ? WHERE id = ?`, int64(stamp), t.machine, p.ID); err != nil {
		return fmt.Errorf("db: stamp the answer of %s: %w", p.ID, mapBusy(err))
	}
	return nil
}

// answerMoves reports whether a project that has no answer takes the moving one's. It does
// not when its own was taken back later: an older answer must not bring itself back.
//
// An answer given without a remote has no stamp, so the time it was given is compared. A
// clock that was set back can then make it look older than it is, and relevo asks again.
func (t *Tx) answerMoves(from, to Project) (bool, error) {
	var own, given string
	var was, is int64
	if err := t.queryRow(`SELECT project.consent, was.consent_at, was.stamp, project.stamp
		FROM project, project AS was WHERE project.id = ? AND was.id = ?`, to.ID, from.ID).
		Scan(orEmpty{&own}, orEmpty{&given}, &was, &is); err != nil {
		return false, fmt.Errorf("db: answer of project %s: %w", from.ID, mapBusy(err))
	}
	if own != "" {
		return false, nil
	}
	if was != 0 {
		return is <= was, nil
	}
	return given > formatTime(hlc.Stamp(is).Time()), nil
}
