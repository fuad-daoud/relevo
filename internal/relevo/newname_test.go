package relevo

import (
	"context"
	"errors"
	"testing"

	"github.com/fuad-daoud/relevo/internal/store"
)

// TestNoNewBindingTakesOneOfRelevosOwnNames pins every way a binding is made on
// this machine: its directory is removed with it, so under such a name it would
// take relevo's own data along.
func TestNoNewBindingTakesOneOfRelevosOwnNames(t *testing.T) {
	t.Parallel()

	const taken = "serve"
	ctx := context.Background()
	for name, start := range map[string]func(Runtime) error{
		"bind": func(rt Runtime) error {
			_, err := Bind(ctx, rt, BindOptions{Name: taken, Candidate: testAgyRef, MasterMindID: testMasterMindName, CWD: t.TempDir()})
			return err
		},
		"bind --worktree": func(rt Runtime) error {
			_, err := Add(ctx, rt, AddOptions{Name: taken, Candidate: testAgyRef, MasterMindID: testMasterMindName, Repo: addRepo(t)})
			return err
		},
		"bind --server": func(rt Runtime) error {
			_, err := Add(ctx, rt, AddOptions{Name: taken, Server: "zen", MasterMindID: testMasterMindName, Repo: addRepo(t)})
			return err
		},
		"bind --branch": func(Runtime) error {
			_, err := DefaultBindingName("feat/" + taken)
			return err
		},
		"a chain's member": func(rt Runtime) error {
			return chainFreeNames(rt, []chainMember{{name: taken}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := newTestRuntime(t, &fakeGit{headCommitID: "commit-head-123"})
			rt.Remote = &fakeRemote{}
			if err := start(rt); !errors.Is(err, store.ErrInvalidName) {
				t.Errorf("err = %v, want store.ErrInvalidName", err)
			}
			if _, err := rt.Store.Load(taken); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("Load = %v, want no binding", err)
			}
		})
	}
}
