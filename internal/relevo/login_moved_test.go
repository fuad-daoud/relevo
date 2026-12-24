package relevo

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/store"
)

// cutOffOnAGoneLogin is a round on opencode whose connection broke, with a session
// under a login that the config has no longer.
func cutOffOnAGoneLogin(t *testing.T, fr *fakeRunner) (Runtime, store.Binding) {
	t.Helper()
	rt, b := accountRotateSetup(t, fr)
	rt.Accounts = slices.DeleteFunc(testAccounts(), func(a account.Account) bool { return a.Name == b.BuilderAccount })
	rt = at(rt, 10*time.Minute)
	return rt, transportExitOf(t, rt, b, "ses_1", transportErrLine)
}

// A connection error is answered in the same session, which is not there under
// another login: the round starts over on it, and the old session is left to the
// cleanup.
func TestTransportErrorUnderAGoneLoginStartsOver(t *testing.T) {
	t.Parallel()
	fr := newFakeRunner()
	rt, b := cutOffOnAGoneLogin(t, fr)
	fa := &fakeOpencodeAuth{active: "ClinePass 2"}
	rt.OpencodeAuth = fa

	got, err := reconcile(t, rt, b)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if want := []opencodeFlip{{"cline-pass", "ClinePass 1"}}; !slices.Equal(fa.switches, want) {
		t.Errorf("opencode's login moved %v, want %v: the process runs on it", fa.switches, want)
	}
	if len(fr.specs) != 2 || anyArgContains(fr.specs[1].Argv, "ses_1") || !anyArgContains(fr.specs[1].Argv, rt.Store.PromptPath(b.Name, b.Round)) {
		t.Fatalf("%d starts, the last with %v; want a second one with the round's prompt and no session", len(fr.specs), fr.specs[len(fr.specs)-1].Argv)
	}
	if got.State != store.StateActive || got.BuilderCandidate != testOpencodeRef || got.BuilderAccount != "cp1" || got.RoundSwitches != 0 || len(got.RoundExcluded) != 0 {
		t.Errorf("%s with %q on %q, switches %d, excluded %v; want it active with the same candidate on cp1, nothing counted",
			got.State, got.BuilderCandidate, got.BuilderAccount, got.RoundSwitches, got.RoundExcluded)
	}
	if !got.RoundStartedAt.Equal(b.RoundStartedAt) || got.Progress == nil || !got.Progress.ResumedAt.IsZero() {
		t.Errorf("started at %s with progress %+v, want the kept clock and no resume", got.RoundStartedAt, got.Progress)
	}
	if len(got.AbandonedSessions) != 1 || got.AbandonedSessions[0].ID != "ses_1" {
		t.Errorf("abandoned = %v, want ses_1", got.AbandonedSessions)
	}
	sw := switches(t, rt)
	if len(sw) != 1 || !strings.HasPrefix(sw[0].Note, "relaunched builder (transport error: ") ||
		!strings.HasSuffix(sw[0].Note, "its session stays with login cp2, which the round has left for cp1): picked "+testOpencodeRef+" for builder: same candidate, not counted") {
		t.Errorf("switch entries = %+v, want one relaunch that says why", sw)
	}
}

// When the start on the new login fails too, the round takes the path of any
// builder that exited without a report.
func TestAFailedStartOnTheNewLoginTakesTheExitPath(t *testing.T) {
	t.Parallel()
	fr := newFakeRunner()
	rt, b := cutOffOnAGoneLogin(t, fr)
	tries := 0
	fr.onStart = func() {
		fr.startErr = nil
		if tries++; tries == 1 {
			fr.startErr = errors.New("no such binary")
		}
	}

	got, err := reconcile(t, rt, b)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if tries != 2 || got.State != store.StateActive || got.BuilderCandidate != testClaudeRef || !slices.Contains(got.RoundExcluded, testOpencodeRef) {
		t.Errorf("after %d tries: %s with %q, excluded %v; want the next candidate running and %q excluded",
			tries, got.State, got.BuilderCandidate, got.RoundExcluded, testOpencodeRef)
	}
}

// A planner whose plan has no steps is asked again through its session. Under
// another login it writes the plan anew, and the marker of the first try must not
// close the round on it.
func TestPlanNudgeUnderAGoneLoginStartsOver(t *testing.T) {
	t.Parallel()
	rt, b, fr := planWriterReader(t, "The plan is at /tmp/plan.md.")
	ref, err := candidate.ParseRef(b.BuilderCandidate)
	if err != nil {
		t.Fatal(err)
	}
	b.BuilderAccount = "desk"
	rt.Accounts = account.Set{{Name: "home", Harness: account.Kind(ref.Harness), Groups: []string{ref.Provider}, ConfigDir: t.TempDir()}}
	before := len(fr.specs)

	got, err := reconcile(t, rt, b)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(fr.specs) != before+1 || anyArgContains(fr.specs[before].Argv, "S1") || anyArgContains(fr.specs[before].Argv, planNudgeNote) {
		t.Fatalf("%d starts after %d, the last with %v; want one more without the session and its nudge", len(fr.specs), before, fr.specs[len(fr.specs)-1].Argv)
	}
	if got.State != store.StateActive || got.BuilderAccount != "home" {
		t.Errorf("%s on %q, want active on home", got.State, got.BuilderAccount)
	}
	if _, err := os.Stat(rt.Store.DonePath(b.Name, b.Round)); err == nil {
		t.Error("the marker is still there: the round would close on it at once")
	}
}

// After a daemon restart opencode's login is moved too.
func TestRestartUnderAGoneLoginMovesOpencodesLogin(t *testing.T) {
	t.Parallel()
	fr := newFakeRunner()
	rt, b := accountRotateSetup(t, fr)
	rt.Accounts = slices.DeleteFunc(testAccounts(), func(a account.Account) bool { return a.Name == b.BuilderAccount })
	fa := &fakeOpencodeAuth{active: "ClinePass 2"}
	rt.OpencodeAuth = fa
	rt = loseProcess(rt, &b, true)

	got, err := reconcile(t, rt, b)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if want := []opencodeFlip{{"cline-pass", "ClinePass 1"}}; got.BuilderAccount != "cp1" || !slices.Equal(fa.switches, want) {
		t.Errorf("recorded on %q, opencode's login moved %v; want cp1 and %v", got.BuilderAccount, fa.switches, want)
	}
	if len(fr.specs) != 2 || anyArgContains(fr.specs[1].Argv, "sess-1") {
		t.Errorf("%d starts, the last with %v; want a second one without the session", len(fr.specs), fr.specs[len(fr.specs)-1].Argv)
	}
}
