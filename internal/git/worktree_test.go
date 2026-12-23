package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAddWorktree(t *testing.T) {
	ctx := context.Background()
	repoDir, first, second := repoWithTwoCommits(t)
	client := NewClient("git", 5*time.Second, DefaultMaxPatchBytes)
	statusBefore := runGit(t, repoDir, "status", "--porcelain")

	wtDir := filepath.Join(t.TempDir(), "wt1")
	branch := "relevo/test-wt"
	if err := client.AddWorktree(ctx, repoDir, wtDir, branch, first); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	if fi, err := os.Stat(wtDir); err != nil || !fi.IsDir() {
		t.Fatalf("worktree directory %s does not exist or is not a directory", wtDir)
	}
	wtHead, err := client.HeadCommit(ctx, wtDir)
	if err != nil {
		t.Fatalf("HeadCommit on worktree: %v", err)
	}
	if wtHead != first {
		t.Fatalf("worktree HEAD is %s, want %s", wtHead, first)
	}
	if got := runGit(t, repoDir, "status", "--porcelain"); got != statusBefore {
		t.Fatalf("source tree status changed: got %q, want %q", got, statusBefore)
	}
	srcHead, err := client.HeadCommit(ctx, repoDir)
	if err != nil {
		t.Fatalf("HeadCommit on repo: %v", err)
	}
	if srcHead != second {
		t.Fatalf("repo HEAD is %s, want %s", srcHead, second)
	}

	// A second worktree on the same branch is refused and leaves nothing behind.
	wtDir2 := filepath.Join(t.TempDir(), "wt2")
	if err := client.AddWorktree(ctx, repoDir, wtDir2, branch, second); !errors.Is(err, ErrBranchExists) {
		t.Fatalf("second AddWorktree got %v, want ErrBranchExists", err)
	}
	if _, err := os.Stat(wtDir2); !os.IsNotExist(err) {
		t.Fatalf("wtDir2 was not cleaned up after error: %v", err)
	}
}

func TestRemoveWorktree(t *testing.T) {
	ctx := context.Background()
	repoDir, first, _ := repoWithTwoCommits(t)
	client := NewClient("git", 5*time.Second, DefaultMaxPatchBytes)

	wtDir := filepath.Join(t.TempDir(), "wt")
	branch := "relevo/test-wt"
	if err := client.AddWorktree(ctx, repoDir, wtDir, branch, first); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}

	// Without force a dirty tree is refused, and the directory stays.
	dirtyFile := filepath.Join(wtDir, "uncommitted.txt")
	writeGitFile(t, wtDir, "uncommitted.txt", "dirty\n")
	if err := client.RemoveWorktree(ctx, repoDir, wtDir, false); !errors.Is(err, ErrWorktreeDirty) {
		t.Fatalf("RemoveWorktree on dirty tree got %v, want ErrWorktreeDirty", err)
	}
	if _, err := os.Stat(wtDir); os.IsNotExist(err) {
		t.Fatal("wtDir was removed despite ErrWorktreeDirty")
	}

	if err := os.Remove(dirtyFile); err != nil {
		t.Fatal(err)
	}
	if err := client.RemoveWorktree(ctx, repoDir, wtDir, false); err != nil {
		t.Fatalf("RemoveWorktree on clean tree failed: %v", err)
	}
	if _, err := os.Stat(wtDir); !os.IsNotExist(err) {
		t.Fatal("wtDir still exists after successful RemoveWorktree")
	}

	// The branch holds commits and must survive the worktree removal.
	exists, err := client.BranchExists(ctx, repoDir, branch)
	if err != nil {
		t.Fatalf("BranchExists after removal: %v", err)
	}
	if !exists {
		t.Fatal("branch was removed after RemoveWorktree; branch must survive")
	}
	if got := strings.TrimSpace(runGit(t, repoDir, "rev-parse", "refs/heads/"+branch)); got != first {
		t.Fatalf("branch resolves to %s, want %s", got, first)
	}
}

func TestRemoveWorktreeForce(t *testing.T) {
	ctx := context.Background()
	repoDir, first, _ := repoWithTwoCommits(t)
	client := NewClient("git", 5*time.Second, DefaultMaxPatchBytes)

	wtDir := filepath.Join(t.TempDir(), "wt3")
	if err := client.AddWorktree(ctx, repoDir, wtDir, "relevo/test-wt3", first); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	writeGitFile(t, wtDir, "dirty.txt", "dirty")

	if err := client.RemoveWorktree(ctx, repoDir, wtDir, true); err != nil {
		t.Fatalf("RemoveWorktree with force: true failed: %v", err)
	}
	if _, err := os.Stat(wtDir); !os.IsNotExist(err) {
		t.Fatal("wtDir3 still exists after forced RemoveWorktree")
	}
}

func TestAddWorktreeCleansUpOnError(t *testing.T) {
	ctx := context.Background()
	repoDir, _, _ := repoWithTwoCommits(t)
	client := NewClient("git", 5*time.Second, DefaultMaxPatchBytes)

	wtDir := filepath.Join(t.TempDir(), "wt-bad")
	err := client.AddWorktree(ctx, repoDir, wtDir, "relevo/bad", "0000000000000000000000000000000000000000")
	if err == nil {
		t.Fatal("AddWorktree with invalid commit expected error, got nil")
	}
	if _, err := os.Stat(wtDir); !os.IsNotExist(err) {
		t.Fatal("wtDir was not cleaned up on error")
	}
}

// TestAddWorktreeLeavesATreeThatWasThere pins that a failed add removes nothing it did not
// make: the tree of a binding that is no more can lie at the path, with work in it.
func TestAddWorktreeLeavesATreeThatWasThere(t *testing.T) {
	repoDir, first, _ := repoWithTwoCommits(t)
	wtDir := t.TempDir()
	work := filepath.Join(wtDir, "main.go")
	if err := os.WriteFile(work, []byte("not committed"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := NewClient("git", 5*time.Second, DefaultMaxPatchBytes)
	if err := client.AddWorktree(context.Background(), repoDir, wtDir, "relevo/api", first); err == nil {
		t.Error("a worktree was added over files")
	}
	if body, err := os.ReadFile(work); string(body) != "not committed" {
		t.Errorf("the file that was there = %q, %v", body, err)
	}
}

// slowCheckoutRepo is a repo whose checkouts stall: a smudge filter sleeps,
// so a short-timeout client kills worktree add mid-checkout and leaves the
// locked initializing registration the cleanup must clear.
func slowCheckoutRepo(t *testing.T) string {
	t.Helper()
	dir := initRepo(t)
	script := filepath.Join(t.TempDir(), "slow-smudge.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 5\nexec cat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "config", "filter.slow.smudge", script)
	runGit(t, dir, "config", "filter.slow.clean", "cat")
	writeGitFile(t, dir, ".gitattributes", "*.slow filter=slow\n")
	writeGitFile(t, dir, "data.slow", "payload\n")
	runGit(t, dir, "add", ".gitattributes", "data.slow")
	runGit(t, dir, "commit", "-m", "first")
	return dir
}

func TestAddWorktreeTimeoutRemovesLockedRegistrationAndBranch(t *testing.T) {
	ctx := context.Background()
	repoDir := slowCheckoutRepo(t)
	client := NewClient("git", time.Second, 0)

	wtDir := filepath.Join(resolvedTempDir(t), "wt1")
	branch := "relevo/timeout-wt"
	err := client.AddWorktree(ctx, repoDir, wtDir, branch, "HEAD")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AddWorktree err = %v, want a deadline", err)
	}
	if list := runGit(t, repoDir, "worktree", "list", "--porcelain"); strings.Contains(list, wtDir) {
		t.Fatalf("locked registration still listed after failed AddWorktree:\n%s", list)
	}
	if exists, err := client.BranchExists(ctx, repoDir, branch); err != nil || exists {
		t.Fatalf("BranchExists(%q) = %v, %v, want false, nil", branch, exists, err)
	}
}

// TestAddWorktreeExpiredCallerContextRemovesLockedRegistrationAndBranch is the
// request-deadline case: the caller's context expires mid-checkout while the
// client's own budget is still open, and the cleanup children must not inherit
// that expiry.
func TestAddWorktreeExpiredCallerContextRemovesLockedRegistrationAndBranch(t *testing.T) {
	repoDir := slowCheckoutRepo(t)
	client := NewClient("git", time.Minute, 0)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	wtDir := filepath.Join(resolvedTempDir(t), "wt-expired")
	branch := "relevo/expired-ctx"
	err := client.AddWorktree(ctx, repoDir, wtDir, branch, "HEAD")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AddWorktree err = %v, want a deadline", err)
	}
	if list := runGit(t, repoDir, "worktree", "list", "--porcelain"); strings.Contains(list, wtDir) {
		t.Fatalf("locked registration still listed after AddWorktree under an expired caller context:\n%s", list)
	}
	if exists, err := client.BranchExists(context.Background(), repoDir, branch); err != nil || exists {
		t.Fatalf("BranchExists(%q) = %v, %v, want false, nil", branch, exists, err)
	}
}

func TestAddDetachedWorktreeTimeoutRemovesLockedRegistration(t *testing.T) {
	ctx := context.Background()
	repoDir := slowCheckoutRepo(t)
	client := NewClient("git", time.Second, 0)

	wtDir := filepath.Join(resolvedTempDir(t), "wt2")
	if err := client.AddDetachedWorktree(ctx, repoDir, wtDir, "HEAD"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AddDetachedWorktree err = %v, want a deadline", err)
	}
	if list := runGit(t, repoDir, "worktree", "list", "--porcelain"); strings.Contains(list, wtDir) {
		t.Fatalf("locked registration still listed after failed AddDetachedWorktree:\n%s", list)
	}
}

// TestAddDetachedWorktreeExpiredCallerContextRemovesLockedRegistration is the
// request-deadline case for the detached add: the caller's context expires
// mid-checkout while the client's own budget is still open, and the deferred
// clear must not inherit that expiry. The add creates no branch, so nothing
// can be asserted about one.
func TestAddDetachedWorktreeExpiredCallerContextRemovesLockedRegistration(t *testing.T) {
	repoDir := slowCheckoutRepo(t)
	client := NewClient("git", time.Minute, 0)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	wtDir := filepath.Join(resolvedTempDir(t), "wt-detached-expired")
	err := client.AddDetachedWorktree(ctx, repoDir, wtDir, "HEAD")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AddDetachedWorktree err = %v, want a deadline", err)
	}
	if list := runGit(t, repoDir, "worktree", "list", "--porcelain"); strings.Contains(list, wtDir) {
		t.Fatalf("locked registration still listed after AddDetachedWorktree under an expired caller context:\n%s", list)
	}
}

func TestCheckoutWorktreeTimeoutRemovesLockedRegistration(t *testing.T) {
	ctx := context.Background()
	repoDir := slowCheckoutRepo(t)
	runGit(t, repoDir, "branch", "feature")
	client := NewClient("git", time.Second, 0)

	wtDir := filepath.Join(resolvedTempDir(t), "wt3")
	if err := client.CheckoutWorktree(ctx, repoDir, wtDir, "feature"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CheckoutWorktree err = %v, want a deadline", err)
	}
	if list := runGit(t, repoDir, "worktree", "list", "--porcelain"); strings.Contains(list, wtDir) {
		t.Fatalf("locked registration still listed after failed CheckoutWorktree:\n%s", list)
	}
	// The checkout creates no branch, so the fix must not delete one either.
	if exists, err := client.BranchExists(ctx, repoDir, "feature"); err != nil || !exists {
		t.Fatalf("BranchExists(%q) = %v, %v, want true, nil", "feature", exists, err)
	}
}

// TestCheckoutWorktreeExpiredCallerContextRemovesLockedRegistration is the
// request-deadline case for the branch checkout: the caller's context expires
// mid-checkout while the client's own budget is still open, and the deferred
// clear must not inherit that expiry.
func TestCheckoutWorktreeExpiredCallerContextRemovesLockedRegistration(t *testing.T) {
	repoDir := slowCheckoutRepo(t)
	runGit(t, repoDir, "branch", "feature")
	client := NewClient("git", time.Minute, 0)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	wtDir := filepath.Join(resolvedTempDir(t), "wt-checkout-expired")
	err := client.CheckoutWorktree(ctx, repoDir, wtDir, "feature")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CheckoutWorktree err = %v, want a deadline", err)
	}
	if list := runGit(t, repoDir, "worktree", "list", "--porcelain"); strings.Contains(list, wtDir) {
		t.Fatalf("locked registration still listed after CheckoutWorktree under an expired caller context:\n%s", list)
	}
	// The checkout creates no branch, so the fix must not delete one either.
	if exists, err := client.BranchExists(context.Background(), repoDir, "feature"); err != nil || !exists {
		t.Fatalf("BranchExists(%q) = %v, %v, want true, nil", "feature", exists, err)
	}
}

// TestRemoveWorktreeMissingButLockedPrunesRegistration is the interrupted-add
// leftover with its directory removed by hand: prune alone skips the locked
// entry, so RemoveWorktree must clear it for DeleteBranch to succeed.
func TestRemoveWorktreeMissingButLockedPrunesRegistration(t *testing.T) {
	ctx := context.Background()
	repoDir := slowCheckoutRepo(t)
	client := NewClient("git", time.Second, 0)

	wtDir := filepath.Join(resolvedTempDir(t), "wt")
	branch := "relevo/missing-locked"
	// A killer that does not clean up: raw worktree add dies mid-checkout and
	// leaves a locked initializing entry, as a crashed helper would.
	killCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	killCmd := exec.CommandContext(killCtx, "git", "worktree", "add", "-b", branch, wtDir, "HEAD")
	killCmd.Dir = repoDir
	_ = killCmd.Run()
	if !errors.Is(killCtx.Err(), context.DeadlineExceeded) {
		t.Fatalf("setup kill did not time out: %v", killCtx.Err())
	}
	if list := runGit(t, repoDir, "worktree", "list", "--porcelain"); !strings.Contains(list, "locked") {
		t.Fatalf("setup left no locked entry:\n%s", list)
	}
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatal(err)
	}

	if err := client.RemoveWorktree(ctx, repoDir, wtDir, true); err != nil {
		t.Fatalf("RemoveWorktree on a missing but locked path = %v, want nil", err)
	}
	if err := client.DeleteBranch(ctx, repoDir, branch); err != nil {
		t.Fatalf("DeleteBranch after removing a missing but locked worktree = %v, want nil", err)
	}
}

// TestRemoveWorktreeMissingButLockedExpiredCallerContextPrunesRegistration is
// the request-deadline case for removing an already-gone worktree: the gone
// path makes the call fast, so the caller's context is cancelled before it
// rather than expiring during it, and the registration clear must not inherit
// that cancellation.
func TestRemoveWorktreeMissingButLockedExpiredCallerContextPrunesRegistration(t *testing.T) {
	ctx := context.Background()
	repoDir := slowCheckoutRepo(t)
	client := NewClient("git", time.Minute, 0)

	wtDir := filepath.Join(resolvedTempDir(t), "wt")
	branch := "relevo/missing-locked-expired-ctx"
	// A killer that does not clean up: raw worktree add dies mid-checkout and
	// leaves a locked initializing entry, as a crashed helper would.
	killCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	killCmd := exec.CommandContext(killCtx, "git", "worktree", "add", "-b", branch, wtDir, "HEAD")
	killCmd.Dir = repoDir
	_ = killCmd.Run()
	if !errors.Is(killCtx.Err(), context.DeadlineExceeded) {
		t.Fatalf("setup kill did not time out: %v", killCtx.Err())
	}
	if list := runGit(t, repoDir, "worktree", "list", "--porcelain"); !strings.Contains(list, "locked") {
		t.Fatalf("setup left no locked entry:\n%s", list)
	}
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatal(err)
	}

	callerCtx, cancelCaller := context.WithCancel(ctx)
	cancelCaller()
	defer cancelCaller()

	if err := client.RemoveWorktree(callerCtx, repoDir, wtDir, true); err != nil {
		t.Fatalf("RemoveWorktree on a missing but locked path under an expired caller context = %v, want nil", err)
	}
	if list := runGit(t, repoDir, "worktree", "list", "--porcelain"); strings.Contains(list, wtDir) {
		t.Fatalf("locked registration still listed after RemoveWorktree under an expired caller context:\n%s", list)
	}
	if err := client.DeleteBranch(context.Background(), repoDir, branch); err != nil {
		t.Fatalf("DeleteBranch after removing a missing but locked worktree under an expired caller context = %v, want nil", err)
	}
}

func TestCheckoutWorktree(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := initRepoWithCommit(t, "file.txt", "v1\n")
	client := NewClient("git", 5*time.Second, DefaultMaxPatchBytes)

	wt1 := filepath.Join(t.TempDir(), "wt1")
	if err := client.AddWorktree(ctx, repoDir, wt1, "feature", "HEAD"); err != nil {
		t.Fatalf("AddWorktree failed: %v", err)
	}
	if err := client.RemoveWorktree(ctx, repoDir, wt1, false); err != nil {
		t.Fatalf("RemoveWorktree failed: %v", err)
	}

	// An existing branch checks out into a new worktree.
	wt2 := filepath.Join(t.TempDir(), "wt2")
	if err := client.CheckoutWorktree(ctx, repoDir, wt2, "feature"); err != nil {
		t.Fatalf("CheckoutWorktree wt2 failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt2, ".git")); err != nil {
		t.Fatalf("wt2/.git does not exist: %v", err)
	}
	if got := strings.TrimSpace(runGit(t, wt2, "rev-parse", "--abbrev-ref", "HEAD")); got != "feature" {
		t.Fatalf("wt2 branch is %q, want %q", got, "feature")
	}

	// The branch is now checked out in wt2, so a second checkout is refused and
	// cleaned up.
	wt3 := filepath.Join(t.TempDir(), "wt3")
	err := client.CheckoutWorktree(ctx, repoDir, wt3, "feature")
	if !errors.Is(err, ErrBranchCheckedOut) {
		t.Fatalf("CheckoutWorktree wt3 got %v, want ErrBranchCheckedOut", err)
	}
	if _, err := os.Stat(wt3); !os.IsNotExist(err) {
		t.Fatalf("wt3 was not cleaned up after error: %v", err)
	}

	// An unknown branch is another error.
	wt4 := filepath.Join(t.TempDir(), "wt4")
	err = client.CheckoutWorktree(ctx, repoDir, wt4, "no-such-branch")
	if err == nil {
		t.Fatal("CheckoutWorktree wt4 expected error, got nil")
	}
	if errors.Is(err, ErrBranchCheckedOut) {
		t.Fatalf("CheckoutWorktree wt4 got ErrBranchCheckedOut, want another error")
	}
}

func TestAddDetachedWorktree(t *testing.T) {
	ctx := context.Background()
	repoDir, first, second := repoWithTwoCommits(t)
	client := NewClient("git", 5*time.Second, DefaultMaxPatchBytes)

	statusBefore := runGit(t, repoDir, "status", "--porcelain")
	branchesBefore := runGit(t, repoDir, "branch", "--format=%(refname)")

	wtDir := filepath.Join(t.TempDir(), "verify-001")
	if err := client.AddDetachedWorktree(ctx, repoDir, wtDir, first); err != nil {
		t.Fatalf("AddDetachedWorktree failed: %v", err)
	}
	if fi, err := os.Stat(wtDir); err != nil || !fi.IsDir() {
		t.Fatalf("worktree directory %s does not exist or is not a directory", wtDir)
	}

	wtHead, err := client.HeadCommit(ctx, wtDir)
	if err != nil {
		t.Fatalf("HeadCommit on worktree: %v", err)
	}
	if wtHead != first {
		t.Fatalf("worktree HEAD is %s, want %s", wtHead, first)
	}

	// Detached: symbolic-ref refuses to name a branch for it.
	if out, err := exec.Command("git", "-C", wtDir, "symbolic-ref", "-q", "HEAD").CombinedOutput(); err == nil {
		t.Fatalf("symbolic-ref succeeded on a detached worktree: %s", string(out))
	}

	if got := runGit(t, repoDir, "status", "--porcelain"); got != statusBefore {
		t.Fatalf("source tree status changed: got %q, want %q", got, statusBefore)
	}
	srcHead, err := client.HeadCommit(ctx, repoDir)
	if err != nil {
		t.Fatalf("HeadCommit on repo: %v", err)
	}
	if srcHead != second {
		t.Fatalf("repo HEAD is %s, want %s", srcHead, second)
	}
	// No branch was created for the throwaway tree.
	if got := runGit(t, repoDir, "branch", "--format=%(refname)"); got != branchesBefore {
		t.Fatalf("branches changed: got %q, want %q", got, branchesBefore)
	}

	if err := client.RemoveWorktree(ctx, repoDir, wtDir, true); err != nil {
		t.Fatalf("RemoveWorktree: %v", err)
	}
	if _, err := os.Stat(wtDir); !os.IsNotExist(err) {
		t.Fatalf("worktree still present after removal: %v", err)
	}
}

// TestRemoveWorktreeAlreadyGone is the contabo case: the directory is gone and
// git no longer lists it, so its stale registration must be pruned before the
// branch can be deleted.
func TestRemoveWorktreeAlreadyGone(t *testing.T) {
	ctx := context.Background()
	client := NewClient("git", 10*time.Second, 0)
	repoDir, head := initRepoWithCommit(t, "file.txt", "v1\n")

	wtDir := filepath.Join(t.TempDir(), "gone")
	if err := client.AddWorktree(ctx, repoDir, wtDir, "relevo/gone", head); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "worktree", "prune")

	if err := client.RemoveWorktree(ctx, repoDir, wtDir, true); err != nil {
		t.Fatalf("RemoveWorktree on a gone path = %v, want nil", err)
	}
	if err := client.DeleteBranch(ctx, repoDir, "relevo/gone"); err != nil {
		t.Fatalf("DeleteBranch after removing a gone worktree = %v, want nil (stale registration pruned)", err)
	}
}

func TestClientWorktreeRepair(t *testing.T) {
	ctx := context.Background()
	tmp := resolvedTempDir(t)

	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit(t, repo, "init")
	runGit(t, repo, "config", "user.name", "Test")
	runGit(t, repo, "config", "user.email", "test@example.com")

	writeGitFile(t, repo, "a.txt", "hello\n")
	runGit(t, repo, "add", "a.txt")
	runGit(t, repo, "commit", "-m", "initial")

	if err := os.MkdirAll(filepath.Join(tmp, "a"), 0o755); err != nil {
		t.Fatalf("mkdir a: %v", err)
	}
	runGit(t, repo, "worktree", "add", filepath.Join(tmp, "a", "wt"))

	// A state-root move renames the directory out from under git.
	if err := os.Rename(filepath.Join(tmp, "a"), filepath.Join(tmp, "b")); err != nil {
		t.Fatalf("move a to b: %v", err)
	}
	moved := filepath.Join(tmp, "b", "wt")

	c := NewClient("git", 10*time.Second, DefaultMaxPatchBytes)
	if err := c.WorktreeRepair(ctx, repo, moved); err != nil {
		t.Fatalf("WorktreeRepair: %v", err)
	}
	if list := runGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, moved) {
		t.Errorf("worktree list does not name %s:\n%s", moved, list)
	}
	runGit(t, moved, "status")
}

// TestWorktreeRepairAfterBareRepoAndWorktreeBothMove pins that a repair driven
// from the moved bare repo is enough when the bare repo and the worktree moved
// together.
func TestWorktreeRepairAfterBareRepoAndWorktreeBothMove(t *testing.T) {
	ctx := context.Background()
	tmp := resolvedTempDir(t)

	a := filepath.Join(tmp, "a")
	if err := os.MkdirAll(a, 0o755); err != nil {
		t.Fatalf("mkdir a: %v", err)
	}

	bare := filepath.Join(a, "r.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatalf("mkdir r.git: %v", err)
	}
	runGit(t, bare, "init", "--bare")
	runGit(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")

	seed := filepath.Join(tmp, "seed")
	runGit(t, tmp, "clone", bare, seed)
	runGit(t, seed, "config", "maintenance.auto", "false")
	runGit(t, seed, "config", "gc.auto", "0")
	writeGitFile(t, seed, "a.txt", "hello\n")
	runGit(t, seed, "add", "a.txt")
	runGit(t, seed, "commit", "-m", "initial")
	runGit(t, seed, "push", "origin", "main")

	runGit(t, bare, "worktree", "add", filepath.Join(a, "wt"), "main")

	if err := os.Rename(a, filepath.Join(tmp, "b")); err != nil {
		t.Fatalf("move a to b: %v", err)
	}
	movedRepo := filepath.Join(tmp, "b", "r.git")
	moved := filepath.Join(tmp, "b", "wt")

	c := NewClient("git", 10*time.Second, DefaultMaxPatchBytes)
	if err := c.WorktreeRepair(ctx, movedRepo, moved); err != nil {
		t.Fatalf("WorktreeRepair: %v", err)
	}
	runGit(t, moved, "status")
}
