package serve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// errWorkRewritten reports a branch that was moved away from commits the server still
// keeps for its client.
var errWorkRewritten = errors.New("the branch no longer holds the commits of the closed round")

// baseRef is where the first round of a binding began, so that its commits can be told
// from the ones its client sent.
func baseRef(recordID string) string { return remote.RoundRefs(recordID) + "base" }

// namedWorkRef is the uncommitted work of a round under the binding's name, where the
// client fetches it as soon as the round closes.
func namedWorkRef(name string, round int) string {
	return fmt.Sprintf("refs/relevo/%s/round-%d", name, round)
}

// keepRound puts refs on what a round left, named by the record id: the branch and the
// refs under the binding's name go with the binding, these stay until the round is
// confirmed. An empty dirty leaves the work ref alone.
func keepRound(ctx context.Context, rt relevo.Runtime, b store.Binding, recordID string, round int, head, dirty string) error {
	bare := b.Serve.BareRepo
	if base := cmp.Or(b.RoundClosedBaselineHead, b.RoundBaselineHead); base != "" {
		_, known, err := rt.Git.RefSHA(ctx, bare, baseRef(recordID))
		if err != nil {
			return err
		}
		if !known {
			if err := rt.Git.UpdateRef(ctx, bare, baseRef(recordID), base, ""); err != nil {
				return err
			}
		}
	}
	if err := rt.Git.UpdateRef(ctx, bare, remote.RoundHeadRef(recordID, round), head, ""); err != nil || dirty == "" {
		return err
	}
	return rt.Git.UpdateRef(ctx, bare, remote.RoundWorkRef(recordID, round), dirty, "")
}

// keptHead is the commit round ended at, "" when no ref keeps one.
func keptHead(ctx context.Context, rt relevo.Runtime, bare, recordID string, round int) (string, error) {
	sha, ok, err := rt.Git.RefSHA(ctx, bare, remote.RoundHeadRef(recordID, round))
	if err != nil || !ok {
		return "", err
	}
	return sha, nil
}

// keepLatest puts refs on what the last round of b left when nothing has begun since,
// whether or not that round ever closed: its branch and its tree may hold work that no
// close has recorded. It is called before either goes, and before the round's commits
// are named to a client. A binding that is not live any more, or that shares another's
// tree, has nothing of the kind.
func keepLatest(ctx context.Context, rt relevo.Runtime, b store.Binding, recordID string, round int) error {
	if b.Serve == nil || b.Serve.BareRepo == "" || b.Branch == "" || round < 1 {
		return nil
	}
	bare := b.Serve.BareRepo
	if _, err := os.Stat(bare); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	head, ok, err := rt.Git.RefSHA(ctx, bare, "refs/heads/"+b.Branch)
	if err != nil || !ok {
		return err
	}
	kept, err := keptHead(ctx, rt, bare, recordID, round)
	if err != nil {
		return err
	}
	if kept != "" && kept != head {
		lost, err := rt.Git.RevListCount(ctx, bare, head, kept)
		if err != nil {
			return err
		}
		if lost > 0 {
			return fmt.Errorf("%q round %d: %w", b.Name, round, errWorkRewritten)
		}
	}
	dirty, err := unkeptWork(ctx, rt, b, recordID, round, head)
	if err != nil || (kept == head && dirty == "") {
		return err
	}
	return keepRound(ctx, rt, b, recordID, round, head, dirty)
}

// unkeptWork commits what the binding's tree holds beyond head, "" when that is nothing
// or a ref keeps exactly it already.
func unkeptWork(ctx context.Context, rt relevo.Runtime, b store.Binding, recordID string, round int, head string) (string, error) {
	if b.Worktree == "" {
		return "", nil
	}
	if _, err := os.Lstat(b.Worktree); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	dirty, err := rt.Git.Dirty(ctx, b.Worktree)
	if err != nil || !dirty {
		return "", err
	}
	tree, err := rt.Git.SnapshotTree(ctx, b.Worktree)
	if err != nil {
		return "", err
	}
	work, known, err := rt.Git.RefSHA(ctx, b.Serve.BareRepo, remote.RoundWorkRef(recordID, round))
	if err != nil {
		return "", err
	}
	if known {
		changed, err := rt.Git.ChangedFiles(ctx, b.Serve.BareRepo, work, tree)
		if err != nil || len(changed) == 0 {
			return "", err
		}
	}
	return rt.Git.CommitTree(ctx, b.Serve.BareRepo, tree, head,
		fmt.Sprintf("[relevo] %s: round %d, uncommitted work", b.Name, round))
}

// lastRound is the newest round of b that holds anything.
func lastRound(b store.Binding, entries []store.LogEntry) int {
	if slices.ContainsFunc(entries, func(e store.LogEntry) bool { return e.Round == b.Round }) {
		return b.Round
	}
	return b.Round - 1
}

// keepBeforeRelease keeps the last round's work of a live binding whose branch and tree
// are about to go.
func keepBeforeRelease(ctx context.Context, rt relevo.Runtime, b store.Binding) error {
	if b.Serve == nil {
		return nil
	}
	recordID, err := rt.Store.RecordID(b.Name)
	if err != nil {
		return err
	}
	entries, err := rt.Store.ReadLog(b.Name)
	if err != nil {
		return err
	}
	if err := keepLatest(ctx, rt, b, recordID, lastRound(b, entries)); err != nil {
		return fmt.Errorf("keep the work of %q for its client: %w", b.Name, err)
	}
	return nil
}

// roundCommits names the commits of one round, oldest first, and the commit that holds
// what it left uncommitted. Every commit since the round before that has a ref is the
// round's own, so one whose refs could not be set is covered by the next.
func roundCommits(ctx context.Context, rt relevo.Runtime, b store.Binding, recordID string, round int) (commits []string, dirty string, err error) {
	bare := b.Serve.BareRepo
	if bare == "" {
		return nil, "", nil
	}
	refs, err := rt.Git.ListRefs(ctx, bare, remote.RoundRefs(recordID))
	if err != nil {
		return nil, "", err
	}
	if slices.Contains(refs, remote.RoundWorkRef(recordID, round)) {
		if dirty, _, err = rt.Git.RefSHA(ctx, bare, remote.RoundWorkRef(recordID, round)); err != nil {
			return nil, "", err
		}
	}
	head := remote.RoundHeadRef(recordID, round)
	if !slices.Contains(refs, head) {
		return nil, dirty, nil
	}
	from := ""
	if slices.Contains(refs, baseRef(recordID)) {
		from = baseRef(recordID)
	}
	before := 0
	for _, ref := range refs {
		n, err := strconv.Atoi(strings.TrimPrefix(ref, remote.RoundRefs(recordID)+"head-"))
		if err == nil && n < round && n > before {
			from, before = ref, n
		}
	}
	commits, err = rt.Git.RevList(ctx, bare, from, head)
	return commits, dirty, err
}

// keepHeld puts refs on what a live binding's round left where the close could not, or
// where the round halted and never closed. last says that it is the newest round.
func keepHeld(ctx context.Context, rt relevo.Runtime, b store.Binding, recordID string, round int, last bool) error {
	if b.Serve == nil || b.Serve.BareRepo == "" || b.Branch == "" {
		return nil
	}
	bare := b.Serve.BareRepo
	kept, err := keptHead(ctx, rt, bare, recordID, round)
	if err != nil {
		return err
	}
	if kept == "" && round == b.Serve.ClosedRound && b.Serve.ResultCommit != "" {
		if err := keepRound(ctx, rt, b, recordID, round, b.Serve.ResultCommit, b.Serve.DirtyCommit); err != nil {
			return err
		}
	}
	if err := adoptNamedWork(ctx, rt, b, recordID, round); err != nil || !last || b.State != store.StateDone {
		return err
	}
	return keepLatest(ctx, rt, b, recordID, round)
}

// adoptNamedWork keeps the uncommitted work of a round that only the ref under the
// binding's name holds, which goes with the name.
func adoptNamedWork(ctx context.Context, rt relevo.Runtime, b store.Binding, recordID string, round int) error {
	bare := b.Serve.BareRepo
	if _, kept, err := rt.Git.RefSHA(ctx, bare, remote.RoundWorkRef(recordID, round)); err != nil || kept {
		return err
	}
	work, ok, err := rt.Git.RefSHA(ctx, bare, namedWorkRef(b.Name, round))
	if err != nil || !ok {
		return err
	}
	return rt.Git.UpdateRef(ctx, bare, remote.RoundWorkRef(recordID, round), work, "")
}
