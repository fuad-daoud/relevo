package relevo

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/consult"
	"github.com/fuad-daoud/relevo/internal/store"
)

// owedVerify is owedRepair where the round is to have a reviewer too.
func owedVerify(t *testing.T) (Runtime, *fakeRunner) {
	t.Helper()
	rt, fr := owedRepair(t)
	rt.Git = &fakeGit{headCommitID: "head1"}
	b := chainBinding(t, rt, "webshop")
	b.OwedVerify = "git diff before after"
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	return rt, fr
}

// reviewersOf is how many reviewers a binding has been given.
func reviewersOf(b store.Binding) int {
	n := 0
	for _, c := range b.Consults {
		if c.Role == consult.VerifyRole {
			n++
		}
	}
	return n
}

// TestAnOwedReviewerStartsBeforeTheOwedRepair pins the order of what a close owes: the
// reviewer reads the round as it closed, with its check, and the repair changes that tree.
func TestAnOwedReviewerStartsBeforeTheOwedRepair(t *testing.T) {
	t.Parallel()
	rt, fr := owedVerify(t)
	b := chainReconcile(t, rt, "webshop")
	if reviewersOf(b) != 1 || len(sentAs(t, rt, 2)) != 0 || b.OwedVerify != "" || b.OwedRepair != 1 {
		t.Fatalf("%d reviewers with round 2 sent as %q, owing %q and the repair of %d; want one reviewer and the repair still owed",
			reviewersOf(b), sentAs(t, rt, 2), b.OwedVerify, b.OwedRepair)
	}
	asked := strings.Join(fr.specs[len(fr.specs)-1].Argv, " ")
	for _, want := range []string{"Verify round 1 of", "git diff before after", rt.Store.GateLogPath("webshop", 1)} {
		if !strings.Contains(asked, want) {
			t.Errorf("the reviewer is not asked about %q", want)
		}
	}
	for range 3 {
		b = chainReconcile(t, rt, "webshop")
	}
	if notes := sentAs(t, rt, 2); reviewersOf(b) != 1 || !slices.Equal(notes, []string{"repair 1/1"}) {
		t.Errorf("%d reviewers and round 2 sent as %q, want one reviewer and one repair", reviewersOf(b), notes)
	}
}

// TestWhatEndsAnOwedReviewer pins that a person's send, done or unbind ends it, and a stop,
// which cancels the repair round, does not: that round is not started, and this one is over.
func TestWhatEndsAnOwedReviewer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, tc := range map[string]struct {
		act       func(*testing.T, Runtime)
		reviewers int
	}{
		"a stop": {func(t *testing.T, rt Runtime) {
			if _, err := Stop(ctx, rt, "webshop", StopOptions{}); err != nil {
				t.Fatalf("Stop: %v", err)
			}
		}, 1},
		"a send": {func(t *testing.T, rt Runtime) {
			if _, err := Send(ctx, rt, "webshop", writePlan(t, "do it my way"), SendOptions{}); err != nil {
				t.Fatalf("Send: %v", err)
			}
		}, 0},
		"a round that began and left the mark": {func(t *testing.T, rt Runtime) {
			if _, err := Send(ctx, rt, "webshop", writePlan(t, "do it my way"), SendOptions{}); err != nil {
				t.Fatalf("Send: %v", err)
			}
			b := chainBinding(t, rt, "webshop")
			b.OwedVerify = "none"
			if err := rt.Store.Save(b); err != nil {
				t.Fatal(err)
			}
		}, 0},
		"an unbind that keeps the worktree": {func(t *testing.T, rt Runtime) {
			b := chainBinding(t, rt, "webshop")
			b.Worktree, b.OwedRepair = t.TempDir(), 0
			if err := rt.Store.Save(b); err != nil {
				t.Fatal(err)
			}
			rt.Git = nil // with none to judge it by, the worktree is kept
			if _, err := Unbind(ctx, rt, "webshop", false); !errors.Is(err, ErrWorktreeKept) {
				t.Fatalf("Unbind = %v, want the binding kept with its worktree", err)
			}
		}, 0},
		"done": {func(t *testing.T, rt Runtime) {
			if _, err := Done(ctx, rt, "webshop"); err != nil {
				t.Fatalf("Done: %v", err)
			}
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, _ := owedVerify(t)
			tc.act(t, rt)
			for range 2 {
				chainReconcile(t, rt, "webshop")
			}
			if b := chainBinding(t, rt, "webshop"); reviewersOf(b) != tc.reviewers || b.OwedVerify != "" {
				t.Errorf("%d reviewers, owing %q; want %d and nothing owed", reviewersOf(b), b.OwedVerify, tc.reviewers)
			}
		})
	}
}

// TestAReviewerThatCannotStartIsNotOwedForever pins that a start which fails is told in the
// log once, and leaves no reviewer on the binding.
func TestAReviewerThatCannotStartIsNotOwedForever(t *testing.T) {
	t.Parallel()
	rt, fr := owedVerify(t)
	fr.startErr = errors.New("no such program")
	b := chainReconcile(t, rt, "webshop")
	if reviewersOf(b) != 0 || b.OwedVerify != "" {
		t.Errorf("the binding has %+v and owes %q, want no reviewer and nothing owed", b.Consults, b.OwedVerify)
	}
	var said []string
	for _, e := range chainLog(t, rt, "webshop") {
		if e.Direction == store.DirToConsult {
			said = append(said, e.Note)
		}
	}
	if len(said) != 1 || said[0] != "verify skipped: spawn failed: no such program" {
		t.Errorf("the log says %q, want the skip once", said)
	}
}

// TestOnlyAMarkedCloseGetsAReviewer pins that a round whose runner left without its marker
// closes with no reviewer, and owes none.
func TestOnlyAMarkedCloseGetsAReviewer(t *testing.T) {
	t.Parallel()
	fr := newFakeRunner()
	rt, b := sentHeadless(t, fr)
	rt.Git = &fakeGit{headCommitID: "head1"}
	b.RoundVerify = true
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rt.Store.ReportPath("webshop", 1), []byte("done"), 0o644); err != nil {
		t.Fatal(err)
	}
	fr.script(b.Builder.PID, false)
	fr.exit(b.Builder.PID, 0)
	for range 2 {
		b = chainReconcile(t, rt, "webshop")
	}
	if b.Round != 2 || reviewersOf(b) != 0 || b.OwedVerify != "" {
		t.Errorf("round %d with %d reviewers, owing %q; want round 2, none and nothing owed", b.Round, reviewersOf(b), b.OwedVerify)
	}
}

// TestAMarkedCloseWithoutAReportGetsAReviewer pins that the marker alone asks for the
// reviewer: it reads the diff, which is there without a report too.
func TestAMarkedCloseWithoutAReportGetsAReviewer(t *testing.T) {
	t.Parallel()
	fr := newFakeRunner()
	rt, b := sentHeadless(t, fr)
	rt.Git = &fakeGit{headCommitID: "head1"}
	b.RoundVerify = true
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	touch(t, rt.Store.DonePath("webshop", 1))
	fr.script(b.Builder.PID, false)
	fr.exit(b.Builder.PID, 0)
	for range 2 {
		b = chainReconcile(t, rt, "webshop")
	}
	if b.Round != 2 || reviewersOf(b) != 1 || b.OwedVerify != "" {
		t.Errorf("round %d with %d reviewers, owing %q; want round 2, one and nothing owed", b.Round, reviewersOf(b), b.OwedVerify)
	}
	closed, found, err := rt.Store.PendingForMasterMind("webshop")
	if err != nil || !found || closed.Note != "noreport" {
		t.Errorf("the close is noted %q (found=%v err=%v), want noreport", closed.Note, found, err)
	}
}
