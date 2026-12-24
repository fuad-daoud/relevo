package relevo

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/flock"
	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/launch"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

const cutChildEnv = "RELEVO_CUT_CHILD_DIR"

// afterCut is git with something that happens right after a worktree was cut.
type afterCut struct {
	Git
	then func()
}

func (g afterCut) AddWorktree(ctx context.Context, dir, path, branch, commit string) error {
	err := g.Git.AddWorktree(ctx, dir, path, branch, commit)
	g.then()
	return err
}

// cutRuntime is a runtime on the state folder and the repository in dir.
func cutRuntime(t *testing.T, dir string) Runtime {
	t.Helper()
	rt, _ := chainRuntime(t)
	rt.Store = storetest.At(t, filepath.Join(dir, "state"))
	rt.Git = git.NewClient("git", 0, 0)
	launch.SettleWith(rt.Store, rt.Runner, rt.Now)
	return rt
}

// startIn starts the chain shop, or the binding shop, from the repository in dir.
func startIn(t *testing.T, rt Runtime, dir, what string) error {
	t.Helper()
	if what == "binding" {
		repo := filepath.Join(dir, "repo")
		_, err := Add(context.Background(), rt, AddOptions{Name: "shop", Repo: repo, MasterMindID: testMasterMindName, Candidate: testClaudeRef})
		return err
	}
	_, err := ChainStart(context.Background(), rt, startedChainOptions(t, ChainOptions{}))
	return err
}

// cutDir is a folder with a repository, which the test then works in as a person does.
func cutDir(t *testing.T) (dir string) {
	t.Helper()
	dir = t.TempDir()
	repo := filepath.Join(dir, "repo")
	if err := os.Rename(readerRepo(t), repo); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	return dir
}

// diesAfterCut runs a start in another process, which dies when it has cut the worktree and
// before it saves anything.
func diesAfterCut(t *testing.T, what string) (dir string) {
	t.Helper()
	dir = cutDir(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestAStartAfterADeathCutsAgain$/^"+what+"$")
	cmd.Env = append(os.Environ(), cutChildEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "cut\n") {
		t.Fatalf("the child was not killed after the cut: %v\n%s", err, out)
	}
	return dir
}

// TestAStartAfterADeathCutsAgain: a start that died between the cut of its worktree and the
// save leaves both behind, and the same start again is not refused for it.
func TestAStartAfterADeathCutsAgain(t *testing.T) {
	for _, what := range []string{"chain", "binding"} {
		t.Run(what, func(t *testing.T) {
			if dir := os.Getenv(cutChildEnv); dir != "" {
				rt := cutRuntime(t, dir)
				rt.Git = afterCut{rt.Git, func() {
					_, _ = os.Stdout.WriteString("cut\n")
					me, err := os.FindProcess(os.Getpid())
					if err == nil {
						err = me.Kill()
					}
					if err != nil {
						panic(err)
					}
					select {}
				}}
				t.Fatalf("the start got to its end: %v", startIn(t, rt, dir, what))
			}
			dir := diesAfterCut(t, what)
			rt := cutRuntime(t, dir)
			if err := startIn(t, rt, dir, what); err != nil {
				t.Fatal(err)
			}
			b, err := rt.Store.Load("shop")
			if err != nil {
				t.Fatal(err)
			}
			if tree, err := rt.Git.CurrentBranch(context.Background(), b.Worktree); err != nil || tree != "relevo/shop" {
				t.Errorf("the worktree is on %q, %v, want relevo/shop", tree, err)
			}
			if what == "chain" {
				if row := flowChainRow(t, rt); row.Status != string(workflow.StatusRunning) || runnerOf(t, rt).started != 1 {
					t.Errorf("the chain is %s after %d starts, want it running after 1", row.Status, runnerOf(t, rt).started)
				}
			}
		})
	}
}

// TestWorkIsNeverTakenForADeadCut: what a person did in the worktree or on the branch stays,
// and so does a branch that has no worktree in relevo's place.
func TestWorkIsNeverTakenForADeadCut(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, repo, tree string){
		"a file":   func(t *testing.T, _, tree string) { writeTestFile(t, filepath.Join(tree, "new.txt"), "work") },
		"a commit": func(t *testing.T, _, tree string) { runGit(t, tree, "commit", "--allow-empty", "-m", "work") },
		"a switch": func(t *testing.T, _, tree string) { runGit(t, tree, "switch", "-c", "mine") },
		"a branch": func(t *testing.T, repo, tree string) { runGit(t, repo, "worktree", "remove", tree) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := diesAfterCut(t, "chain")
			rt := cutRuntime(t, dir)
			repo, tree := filepath.Join(dir, "repo"), rt.Store.WorktreePath("shop")
			change(t, repo, tree)
			was := runGit(t, repo, "rev-parse", "relevo/shop")
			if err := startIn(t, rt, dir, "chain"); !errors.Is(err, git.ErrBranchExists) {
				t.Errorf("err = %v, want the branch in the way", err)
			}
			if is := runGit(t, repo, "rev-parse", "relevo/shop"); is != was {
				t.Errorf("the branch is at %s, want it left at %s", is, was)
			}
			kept := map[string]string{"a file": "new.txt", "a commit": "a.txt", "a switch": "a.txt"}[name]
			if _, err := os.Stat(filepath.Join(tree, kept)); kept != "" && err != nil {
				t.Errorf("the worktree: %v", err)
			}
		})
	}
}

// TestAStartThatIsNotSavedYetIsNotDead: a second start of the name waits for the first one,
// and then finds it saved. A bind and a chain cut alike, so each holds off both.
func TestAStartThatIsNotSavedYetIsNotDead(t *testing.T) {
	for _, tc := range []struct {
		first, second string
		processes     int
	}{
		{"chain", "chain", 1},
		{"chain", "binding", 1},
		{"binding", "chain", 0}, // a bind starts no runner, only its first round does
		{"binding", "binding", 0},
	} {
		t.Run(tc.first+" then "+tc.second, func(t *testing.T) {
			dir := cutDir(t)
			first, second := cutRuntime(t, dir), cutRuntime(t, dir)
			over := make(chan error, 1)
			first.Git = afterCut{first.Git, func() {
				if _, err := flock.Acquire(context.Background(), filepath.Join(dir, "state", cutLockName), 0); !errors.Is(err, flock.ErrTimeout) {
					t.Errorf("the lock on a cut that is not saved yet: %v, want it held", err)
				}
				go func() { over <- startIn(t, second, dir, tc.second) }()
			}}
			if err := startIn(t, first, dir, tc.first); err != nil {
				t.Fatal(err)
			}
			if err := <-over; err == nil {
				t.Error("the second start was not refused")
			}
			if _, err := os.Stat(first.Store.WorktreePath("shop")); err != nil {
				t.Errorf("the worktree of the first: %v", err)
			}
			if n := runnerOf(t, first).started + runnerOf(t, second).started; n != tc.processes {
				t.Errorf("%d processes were started, want %d", n, tc.processes)
			}
		})
	}
}
