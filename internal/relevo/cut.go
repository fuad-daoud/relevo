package relevo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fuad-daoud/relevo/internal/flock"
	"github.com/fuad-daoud/relevo/internal/tmpdir"
)

const (
	// cutLockName is the lock a start holds from the cut of its worktree until it is saved, so
	// that a cut nobody saved, found under the lock, is one whose start has died.
	cutLockName  = ".cut.lock"
	cutLockLimit = time.Minute
)

func holdCut(ctx context.Context, rt Runtime) (release func(), err error) {
	if err := os.MkdirAll(rt.Store.Root(), tmpdir.StateRootMode); err != nil {
		return nil, fmt.Errorf("create state root: %w", err)
	}
	release, err = flock.Acquire(ctx, filepath.Join(rt.Store.Root(), cutLockName), cutLockLimit)
	if err != nil {
		return nil, fmt.Errorf("wait for another start to save its worktree: %w", err)
	}
	return release, nil
}

// DropDeadCut removes the worktree and the branch relevo/<name> that a start left which died
// before it saved anything, and reports whether it did. Nothing was ever saved under the name
// then, and the worktree, which is in relevo's own place, is as it was cut from commit or from
// one before it. Whatever is in doubt stays, as the work of a person. The caller holds what
// keeps other starts out.
func DropDeadCut(ctx context.Context, rt Runtime, repo, name, commit string) bool {
	worktree, branch := rt.Store.WorktreePath(name), "relevo/"+name
	if chainFreeNames(rt, []chainMember{{name: name}}) != nil {
		return false
	}
	if on, err := rt.Git.CurrentBranch(ctx, worktree); err != nil || on != branch {
		return false
	}
	if work, err := rt.Git.RevListCount(ctx, repo, commit, "refs/heads/"+branch); err != nil || work != 0 {
		return false
	}
	// Without force, which refuses a worktree with a change in it.
	if err := rt.Git.RemoveWorktree(ctx, repo, worktree, false); err != nil {
		return false
	}
	return rt.Git.DeleteBranch(ctx, repo, branch) == nil
}
