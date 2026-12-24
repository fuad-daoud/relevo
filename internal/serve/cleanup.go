package serve

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// waitingGrace is how long an unconfirmed DONE binding keeps its worktree. Everything
// else of it stays until a machine has it.
const waitingGrace = 7 * 24 * time.Hour

// ackedGrace is how long a confirmed DONE binding stays before it is collected: a
// client that has just run `relevo done` reads the binding's view right after, and one
// whose confirmation got no answer sends it again. Neither may get a 404 because the
// server's next tick collected the binding.
const ackedGrace = time.Hour

// quiet reports whether a served binding is done and nothing of it runs any more.
func quiet(b store.Binding) bool {
	return b.State == store.StateDone && b.Serve != nil &&
		b.Builder.PID == 0 && b.GateRun == nil &&
		(b.CheckRun == nil || b.CheckRun.Settled()) &&
		!slices.ContainsFunc(b.Consults, store.ConsultActive)
}

// collectSettled deletes the served bindings that their client has all of. An error
// skips that binding, and the next tick tries again.
func (s *Server) collectSettled(ctx context.Context) (int, error) {
	bindingsDir := filepath.Join(s.cfg.Root, "bindings")
	entries, err := os.ReadDir(bindingsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}

	collected := 0
	for _, entry := range entries {
		id, ok := remote.IDFromDir(entry.Name())
		if !entry.IsDir() || !ok {
			warnStrayBindingsEntry(entry.Name())
			continue
		}
		collected += s.collectOwner(ctx, id, s.runtimeAt(filepath.Join(bindingsDir, entry.Name())))
	}
	s.unusedFiles = s.unusedFiles || collected > 0
	if s.unusedFiles {
		s.unusedFiles = !s.collectFiles()
	}
	return collected, nil
}

func (s *Server) collectOwner(ctx context.Context, id remote.ClientID, rt relevo.Runtime) int {
	now := s.cfg.Now()
	live, err := rt.Store.List()
	if err != nil {
		slog.Warn("collect settled: list owner bindings failed", "owner", id, "err", err)
		return 0
	}
	for _, b := range live {
		if !quiet(b) {
			continue
		}
		if err := s.releaseQuiet(ctx, rt, b, now); err != nil {
			slog.Warn("collect settled binding failed", "owner", id, "binding", b.Name, "err", err)
		}
	}
	// A binding released just now is among these, as is one that was unbound, or whose
	// purge a crash stopped.
	removed, err := rt.Store.RemovedServed()
	if err != nil {
		slog.Warn("collect settled: list removed bindings failed", "owner", id, "err", err)
		return 0
	}
	collected := 0
	for _, held := range removed {
		gone, err := purgeRemoved(ctx, rt, held, now)
		switch {
		case err != nil:
			slog.Warn("collect removed binding failed", "owner", id, "binding", held.Binding.Name, "err", err)
		case gone:
			slog.Info("collected settled binding", "owner", id, "binding", held.Binding.Name)
			collected++
		}
	}
	return collected
}

// releaseQuiet takes a done binding off the server's live list once its client has all
// of it. One nobody has confirmed for a week loses its worktree and nothing else.
func (s *Server) releaseQuiet(ctx context.Context, rt relevo.Runtime, b store.Binding, now time.Time) error {
	recordID, err := rt.Store.RecordID(b.Name)
	if err != nil {
		return err
	}
	confirmed, at, err := heldElsewhere(ctx, rt, recordID, b.UpdatedAt, now)
	if err != nil {
		return err
	}
	if !confirmed {
		if now.Sub(at) < waitingGrace {
			return nil
		}
		return releaseWorktree(ctx, rt, b)
	}
	if err := teardownServed(ctx, rt, b); err != nil {
		return err
	}
	res, err := relevo.Unbind(ctx, rt, b.Name, true)
	warnUnstopped(b.Name, res)
	return err
}

// warnUnstopped logs a process that outlived the removal of its binding. No client is there
// to be told.
func warnUnstopped(name string, res relevo.UnbindResult) {
	if res.ProcessErr != "" {
		slog.Warn("a process of a removed binding may still run", "binding", name, "process", res.ProcessErr)
	}
}

// heldElsewhere reports whether the client holds all of the binding, and has done so for a
// while. Each round's manifest is made once more: what was added since the
// confirmation, by whatever way, is on this server alone, and that round is waited for
// again. at is when the binding last changed or was confirmed.
func heldElsewhere(ctx context.Context, rt relevo.Runtime, recordID string, changed, now time.Time) (confirmed bool, at time.Time, err error) {
	rounds, err := rt.Store.ServedRounds(recordID)
	if err != nil {
		return false, changed, err
	}
	at = changed
	for _, r := range rounds {
		if r.ConfirmedAt == nil {
			return false, changed, nil
		}
		if r.ConfirmedAt.After(at) {
			at = *r.ConfirmedAt
		}
	}
	if now.Sub(at) < ackedGrace {
		return false, now, nil
	}
	confirmed = true
	err = rt.Store.WithLock(func(tx *store.Tx) error {
		for _, r := range rounds {
			m, err := roundManifest(ctx, rt, tx, recordID, r.Number)
			if err != nil {
				return err
			}
			if m.Hash() == r.Manifest {
				continue
			}
			confirmed = false
			if err := tx.UnconfirmRound(recordID, r.Number); err != nil {
				return err
			}
		}
		return nil
	})
	return confirmed && err == nil, at, err
}

// purgeRemoved deletes a binding that is off the live list and that its client holds all
// of. Its files are only named less by one, and go when no other binding names them.
func purgeRemoved(ctx context.Context, rt relevo.Runtime, held store.ArchivedBinding, now time.Time) (gone bool, err error) {
	if held.Binding.Serve == nil {
		return false, nil
	}
	// Nobody reads its view any more, so only a repeated confirmation is waited for.
	confirmed, _, err := heldElsewhere(ctx, rt, held.RecordID, time.Time{}, now)
	if err != nil || !confirmed {
		return false, err
	}
	err = rt.Store.WithLock(func(tx *store.Tx) error { return tx.Purge(held.RecordID) })
	if errors.Is(err, db.ErrNotPurgeable) {
		// It holds a round that nothing waits for, so nobody is known to have it.
		slog.Debug("removed binding kept", "binding", held.Binding.Name, "err", err)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// The history is gone, so the refs keep nothing anybody is still to collect. Those
	// that stay go with the repository.
	if err := deleteRefs(ctx, rt, held.Binding.Serve.BareRepo, remote.RoundRefs(held.RecordID)); err != nil {
		slog.Warn("delete the refs of a collected binding", "binding", held.Binding.Name, "err", err)
	}
	return true, nil
}

// collectFiles removes the saved files that no row names any more, of any client. It
// answers false when it has to be tried again.
func (s *Server) collectFiles() bool {
	if s.cfg.DB == nil {
		return true
	}
	dir := db.FilesDir(s.cfg.DB.Dir())
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return true
	}
	removed, err := filestore.At(dir).Collect(s.cfg.DB.FileUsed)
	if err != nil {
		slog.Warn("collect unused files failed", "err", err)
		return false
	}
	if removed > 0 {
		slog.Info("collected unused files", "files", removed)
	}
	return true
}

// releaseWorktree removes the worktree of a done binding whose client is away. What is
// uncommitted in it is kept as a commit first.
func releaseWorktree(ctx context.Context, rt relevo.Runtime, b store.Binding) error {
	if b.Worktree == "" {
		return nil
	}
	if _, err := os.Lstat(b.Worktree); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := keepBeforeRelease(ctx, rt, b); err != nil {
		return err
	}
	slog.Info("released the worktree of a binding nobody has collected", "binding", b.Name, "worktree", b.Worktree)
	return rt.Git.RemoveWorktree(ctx, b.Serve.BareRepo, b.Worktree, true)
}

func releaseServedRefs(ctx context.Context, rt relevo.Runtime, b store.Binding) error {
	if b.Serve == nil || b.Serve.BareRepo == "" {
		return nil
	}
	bare := b.Serve.BareRepo
	// A branchless reader (a chain reader that shares the builder's tree) has no
	// branch of its own; its refs/relevo/<name>/* are still its own to drop.
	if b.Branch != "" {
		if err := rt.Git.DeleteBranch(ctx, bare, b.Branch); err != nil {
			return err
		}
	}
	return deleteRefs(ctx, rt, bare, "refs/relevo/"+b.Name+"/")
}

func deleteRefs(ctx context.Context, rt relevo.Runtime, bare, prefix string) error {
	if bare == "" {
		return nil
	}
	refs, err := rt.Git.ListRefs(ctx, bare, prefix)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		if err := rt.Git.DeleteRef(ctx, bare, ref); err != nil {
			return err
		}
	}
	return nil
}

func teardownServed(ctx context.Context, rt relevo.Runtime, b store.Binding) error {
	if b.Serve == nil || b.Serve.BareRepo == "" {
		return nil
	}
	bare := b.Serve.BareRepo
	// A branchless reader names no worktree: removing the empty path would ask
	// git to remove something -- and the builder's tree is not the reader's to
	// remove.
	if b.Worktree != "" {
		if err := rt.Git.RemoveWorktree(ctx, bare, b.Worktree, true); err != nil {
			return err
		}
	}
	return releaseServedRefs(ctx, rt, b)
}

// unusedRepos returns the entries of repos that none of the bindings references.
func unusedRepos(repos []string, bindings []store.Binding) []string {
	var unused []string
	for _, p := range repos {
		cleanP := filepath.Clean(p)
		referenced := false
		for _, b := range bindings {
			var ref string
			if b.Serve != nil {
				ref = b.Serve.BareRepo
			} else {
				ref = b.Repo
			}
			if ref != "" && filepath.Clean(ref) == cleanP {
				referenced = true
				break
			}
		}
		if !referenced {
			unused = append(unused, p)
		}
	}
	return unused
}

// pruneUnusedRepos deletes every bare repo that no binding references, live or still
// waiting for its client. It runs under the tick's admitMu hold, so the set it reads
// is the post-collect one. Each owner's pass runs under the bare-repo pin mutex; see
// pruneOwnerRepos for why the pass and the pins share that mutex.
func (s *Server) pruneUnusedRepos(ctx context.Context) int {
	reposDir := filepath.Join(s.cfg.Root, "repos")
	entries, err := os.ReadDir(reposDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		slog.Warn("prune unused repos: read repos dir failed", "err", err)
		return 0
	}

	pruned := 0
	for _, entry := range entries {
		id, ok := remote.IDFromDir(entry.Name())
		if !entry.IsDir() || !ok {
			slog.Warn("unexpected entry in repos dir", "entry", entry.Name())
			continue
		}

		ownerRepoDir := filepath.Join(reposDir, entry.Name())
		ownerBindingsDir := filepath.Join(s.cfg.Root, "bindings", entry.Name())
		pruned += s.pruneOwnerRepos(id, ownerRepoDir, s.runtimeAt(ownerBindingsDir))
	}

	return pruned
}

// pruneOwnerRepos is one owner's prune pass: list the rows, apply unusedRepos,
// spare every pinned path, delete the rest, and remove the owner's repo dir
// when it emptied. It holds the bare-repo pin mutex across the whole pass, so a
// bind cannot slip in between the row read and the delete: a bind pins the bare
// repo before it creates or absorbs into it and unpins only after the row that
// references it is saved, so the pass sees either the pin or the row -- never
// neither -- and a repo a bind is mid-way into survives even though no row
// names it yet. The mutex is a leaf: nothing below it waits on another server
// lock, so a pin never queues a bind behind a round start and a pass never
// queues one behind an owner section.
func (s *Server) pruneOwnerRepos(id remote.ClientID, ownerRepoDir string, rt relevo.Runtime) int {
	barePins.Lock()
	defer barePins.Unlock()

	live, err := rt.Store.List()
	if err != nil {
		slog.Warn("prune unused repos: list owner bindings failed", "owner", id, "err", err)
		return 0
	}

	// The commits of a removed binding that its client has yet to collect are nowhere
	// else.
	waiting, err := rt.Store.RemovedServed()
	if err != nil {
		slog.Warn("prune unused repos: list removed bindings failed", "owner", id, "err", err)
		return 0
	}
	// One that was given to another client stays in the repository it was made in. Read
	// last: a binding that is given away right now is in one of the two answers.
	handed, err := rt.Store.HandedOver()
	if err != nil {
		slog.Warn("prune unused repos: list the bindings handed over failed", "owner", id, "err", err)
		return 0
	}
	used := live
	for _, held := range append(waiting, handed...) {
		used = append(used, held.Binding)
	}

	repoEntries, err := os.ReadDir(ownerRepoDir)
	if err != nil {
		slog.Warn("prune unused repos: read owner repo dir failed", "owner", id, "err", err)
		return 0
	}

	var ownerRepos []string
	for _, re := range repoEntries {
		if re.IsDir() && strings.HasSuffix(re.Name(), ".git") {
			ownerRepos = append(ownerRepos, filepath.Join(ownerRepoDir, re.Name()))
		}
	}

	pruned := 0
	for _, path := range unusedRepos(ownerRepos, used) {
		if pinnedLocked(path) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			slog.Warn("prune unused bare repo failed", "owner", id, "repo", filepath.Base(path), "err", err)
			continue
		}
		slog.Info("pruned unused bare repo", "owner", id, "repo", filepath.Base(path))
		pruned++
	}

	// A pin may name a repo not created yet: InitBare makes the owner dir
	// first and runs git init inside it, so removing that dir while it is
	// still empty would fail the bind the pin protects.
	if !pinnedUnderLocked(ownerRepoDir) {
		_ = os.Remove(ownerRepoDir)
	}
	return pruned
}
