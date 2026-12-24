package relevo

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// TestARoundClosesInARepositoryThatWasClonedAgain pins a binding whose repository has
// neither its branch nor the last commit it knew: the whole branch comes. One whose
// branch is the mastermind's own is left alone, and says so.
func TestARoundClosesInARepositoryThatWasClonedAgain(t *testing.T) {
	t.Parallel()
	const mirror = "refs/heads/relevo/api"
	for _, adopted := range []bool{false, true} {
		name := "its own branch"
		if adopted {
			name = "an adopted branch"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			rt, k, b := undeliveredRound(t)
			known, head := k.manifest.Commits[0], k.manifest.DirtyCommit
			runGit(t, k.repo, "update-ref", mirror, head)
			runGit(t, b.Repo, "update-ref", "-d", mirror)
			seed := strings.TrimSpace(runGit(t, b.Repo, "rev-parse", "HEAD"))
			runGit(t, b.Repo, "update-ref", "refs/heads/mine", seed)

			b.Round, b.Builder.LastKnown = 1, known
			if adopted {
				b.Branch = "mine"
			}
			if err := rt.Store.Save(b); err != nil {
				t.Fatal(err)
			}
			closed := roundClosedRemote()
			k.getBindingResp, k.roundFileFunc = closed.getBindingResp, closed.roundFileFunc
			k.getBindingResp.ResultCommit = head
			k.roundBundleFunc = func(ctx context.Context, _, _ string, _ int, since string) (io.ReadCloser, error) {
				snap, err := remote.NewBundleTransport(k.git, t.TempDir()).Snapshot(ctx, k.repo, []string{mirror}, since)
				return snap.Body, err
			}

			got, err := reconcile(t, rt, b)
			if err != nil {
				t.Fatal(err)
			}
			if mine := strings.TrimSpace(runGit(t, b.Repo, "rev-parse", "mine")); mine != seed {
				t.Errorf("the mastermind's branch moved to %s, want it left at %s", mine, seed)
			}
			if adopted {
				if got.Round != 1 || got.RemoteAbsorbFailures != 1 || got.Builder.LastKnown != known {
					t.Errorf("round %d with %d failures at %s, want the failure counted", got.Round, got.RemoteAbsorbFailures, got.Builder.LastKnown)
				}
				return
			}
			if got.Round != 2 || got.Builder.LastKnown != head {
				t.Errorf("round %d at %s, want round 1 closed at %s", got.Round, got.Builder.LastKnown, head)
			}
			if sha, _, err := rt.Git.RefSHA(ctx, b.Repo, mirror); err != nil || sha != head {
				t.Errorf("the branch = %q, %v, want %s", sha, err, head)
			}
			if !slices.Contains(k.calls, "RoundBundle:zen:api:1:") {
				t.Errorf("calls = %v, want the whole branch asked for", k.calls)
			}
		})
	}
}

// TestBundleBaseKeepsWhatItCannotCheck pins that only a commit which surely is not there
// costs the whole branch.
func TestBundleBaseKeepsWhatItCannotCheck(t *testing.T) {
	t.Parallel()
	b := remoteBinding("zen")
	b.Builder.LastKnown = "known"
	for name, tc := range map[string]struct {
		rt   Runtime
		want string
	}{
		"no git":       {Runtime{}, "known"},
		"git fails":    {Runtime{Git: &fakeGit{refSHAErr: io.ErrUnexpectedEOF}}, "known"},
		"it is there":  {Runtime{Git: &fakeGit{refSHA: map[string]string{"known": "known"}}}, "known"},
		"it is absent": {Runtime{Git: &fakeGit{refSHA: map[string]string{}}}, ""},
	} {
		if got := bundleBase(context.Background(), tc.rt, b); got != tc.want {
			t.Errorf("%s: base = %q, want %q", name, got, tc.want)
		}
	}
	if got := bundleBase(context.Background(), Runtime{Git: &fakeGit{}}, store.Binding{}); got != "" {
		t.Errorf("a binding that knows no commit = %q, want none", got)
	}
}
