package relevo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

func keptWorktreeRuntime(t *testing.T, kind, name string) (Runtime, *fakeDeleter, string) {
	t.Helper()
	rt := newRuntime(t)
	wt := t.TempDir()
	switch kind {
	case "dirty":
		rt.Git = &fakeGit{dirtyResult: true}
	case "dirty-err":
		rt.Git = &fakeGit{dirtyErr: errors.New("git lock busy")}
	case "no-git":
		rt.Git = nil
	case "remove-fail":
		rt.Git = &fakeGit{removeWorktreeErr: errors.New("git lock locked")}
	}
	d := &fakeDeleter{}
	rt.SessionReaper = d
	b := store.Binding{
		Name: name, CWD: wt, Worktree: wt, State: store.StateActive,
		MasterMind:        store.Endpoint{Kind: "claude", SessionID: "s"},
		Builder:           store.Endpoint{Mode: store.ModeHeadless},
		AbandonedSessions: []store.AbandonedSession{{Kind: "opencode", ID: "ses-earlier"}},
	}
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	return rt, d, wt
}

func TestUnbindKeepsBindingWhenWorktreeKept(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"dirty", "dirty-err", "no-git", "remove-fail"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			rt, d, wt := keptWorktreeRuntime(t, kind, "kept")

			for _, archive := range []bool{false, true} {
				res, err := Unbind(context.Background(), rt, "kept", archive)
				if !errors.Is(err, ErrWorktreeKept) || !errors.Is(err, refusal.ErrRefused) {
					t.Fatalf("Unbind(archive=%v) err = %v, want ErrWorktreeKept and refusal.ErrRefused", archive, err)
				}
				if !strings.Contains(err.Error(), wt) || !strings.Contains(err.Error(), "kept (") || strings.Contains(err.Error(), "--force") {
					t.Errorf("message %q must name the worktree and the reason, with no force hint", err)
				}
				if res.WorktreeKept != wt || res.Archived {
					t.Errorf("result = %+v, want the kept worktree and no archive", res)
				}
				if _, lerr := rt.Store.Load("kept"); lerr != nil {
					t.Fatalf("binding must still load: %v", lerr)
				}
			}
			if len(d.calls) != 0 {
				t.Errorf("sessions deleted for a kept binding: %+v", d.calls)
			}
		})
	}
}

func TestUnbindForceArchivesKeptWorktree(t *testing.T) {
	t.Parallel()

	rt, d, wt := keptWorktreeRuntime(t, "dirty", "kept")
	res, err := UnbindWith(context.Background(), rt, "kept", true, true)
	if err != nil {
		t.Fatalf("UnbindWith force: %v", err)
	}
	if res.WorktreeKept != wt || !res.Archived {
		t.Errorf("result = %+v, want archived with the worktree reported kept", res)
	}
	if _, lerr := rt.Store.Load("kept"); !errors.Is(lerr, store.ErrNotFound) {
		t.Errorf("binding still loads after forced unbind: %v", lerr)
	}
	if len(d.calls) != 1 {
		t.Errorf("deleted sessions = %+v, want the abandoned one", d.calls)
	}
}

func TestUnbindRemoteWorktreeKeptLeavesLocalBinding(t *testing.T) {
	t.Parallel()

	st := storetest.New(t)
	if err := st.Save(remoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	fr := &fakeRemote{unbindErr: &client.HTTPError{Status: 409, Body: remote.ErrorBody{Code: remote.CodeWorktreeKept, Message: "binding api kept"}}}
	rt := Runtime{Store: st, Remote: fr, Now: func() time.Time { return baseTime }}

	_, err := Unbind(context.Background(), rt, "api", false)
	if !errors.Is(err, ErrWorktreeKept) || !strings.Contains(err.Error(), "worktree on zen kept: binding api kept") {
		t.Fatalf("Unbind err = %v, want ErrWorktreeKept naming the server", err)
	}
	if _, lerr := st.Load("api"); lerr != nil {
		t.Fatalf("local binding must stay: %v", lerr)
	}
	if len(fr.unbindForce) != 1 || fr.unbindForce[0] {
		t.Errorf("force sent = %v, want [false]", fr.unbindForce)
	}
}

// A forwarded round's refusal is the head's answer, not a fault to report.
func TestUnbindRemoteForwardedRoundIsARefusal(t *testing.T) {
	t.Parallel()

	st := storetest.New(t)
	if err := st.Save(remoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	const message = "round 1 runs on burst node b1; relevo stop api to stop it"
	fr := &fakeRemote{unbindErr: &client.HTTPError{Status: 409, Body: remote.ErrorBody{Code: remote.CodeRoundOpen, Message: message + ": " + ErrForwardRunning.Error()}}}
	rt := Runtime{Store: st, Remote: fr, Now: func() time.Time { return baseTime }}

	_, err := UnbindWith(context.Background(), rt, "api", false, false)
	if !errors.Is(err, ErrForwardRunning) {
		t.Fatalf("err = %v, want ErrForwardRunning", err)
	}
	if !strings.Contains(err.Error(), message) || strings.Count(err.Error(), ErrForwardRunning.Error()) != 1 {
		t.Errorf("err = %q, want the server's message, naming the refusal once", err)
	}
	if _, lerr := st.Load("api"); lerr != nil {
		t.Errorf("binding gone after a refusal: %v", lerr)
	}
}

func TestUnbindRemoteForcePassesForce(t *testing.T) {
	t.Parallel()

	st := storetest.New(t)
	if err := st.Save(remoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	fr := &fakeRemote{}
	rt := Runtime{Store: st, Remote: fr, Now: func() time.Time { return baseTime }}

	if _, err := UnbindWith(context.Background(), rt, "api", false, true); err != nil {
		t.Fatalf("UnbindWith: %v", err)
	}
	if len(fr.unbindForce) != 1 || !fr.unbindForce[0] {
		t.Errorf("force sent = %v, want [true]", fr.unbindForce)
	}
}

const oldServerKeptBody = "binding api kept: worktree /p/api kept (uncommitted changes); commit or discard the work, then unbind again, or `relevo unbind api --force` archives it anyway; on the server: relevo serve unbind --owner SHA256:abc api --force"

func TestUnbindAdoptsServerKeptWorktree(t *testing.T) {
	t.Parallel()

	st := storetest.New(t)
	if err := st.Save(remoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	fr := &fakeRemote{unbindResp: remote.UnbindResponse{WorktreeKept: "/srv/w/api", KeptReason: "uncommitted changes"}}
	rt := Runtime{Store: st, Remote: fr, Now: func() time.Time { return baseTime }}

	res, err := UnbindWith(context.Background(), rt, "api", false, true)
	if err != nil {
		t.Fatalf("UnbindWith: %v", err)
	}
	if res.WorktreeKept != "/srv/w/api" || res.KeptReason != "uncommitted changes" || res.KeptOn != "zen" {
		t.Fatalf("result = %+v, want the server kept fields plus KeptOn zen", res)
	}
	got := UnbindText("api", res)
	if !strings.Contains(got, "kept worktree /srv/w/api (uncommitted changes) on zen") {
		t.Errorf("text %q lacks the server kept line", got)
	}
	if strings.Contains(got, "git -C") {
		t.Errorf("text %q must not carry a git -C line for a tree on another host", got)
	}
}

// TestUnbindTellsOfAProcessTheServerCouldNotStop: it may still run there, whatever the
// tree's answer is.
func TestUnbindTellsOfAProcessTheServerCouldNotStop(t *testing.T) {
	t.Parallel()

	st := storetest.New(t)
	// A tree on record here is judged here, so the server's answer about its own is not
	// taken: the process is told of all the same.
	b := remoteBinding("zen")
	b.Worktree = "/fake/gone"
	if err := st.Save(b); err != nil {
		t.Fatal(err)
	}
	fr := &fakeRemote{unbindResp: remote.UnbindResponse{WorktreeRemoved: "/srv/w/api", ProcessErr: "gate pid 7: still there"}}
	rt := Runtime{Store: st, Remote: fr, Now: func() time.Time { return baseTime }}

	res, err := UnbindWith(context.Background(), rt, "api", false, true)
	if err != nil {
		t.Fatalf("UnbindWith: %v", err)
	}
	if res.WorktreeKept != "/fake/gone" || res.WorktreeRemoved != "" {
		t.Errorf("result = %+v, want the tree here judged", res)
	}
	if res.ProcessErr != "on zen: gate pid 7: still there" {
		t.Errorf("ProcessErr = %q, want the server's, named", res.ProcessErr)
	}
	if got := UnbindText("api", res); !strings.Contains(got, "on zen: gate pid 7: still there") {
		t.Errorf("text %q does not tell of it", got)
	}
}

func TestUnbindOfAServedBindingNamesTheServerAndTheReason(t *testing.T) {
	t.Parallel()

	st := storetest.New(t)
	if err := st.Save(remoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	fr := &fakeRemote{unbindErr: &client.HTTPError{Status: 409, Body: remote.ErrorBody{Code: remote.CodeWorktreeKept, Message: oldServerKeptBody}}}
	rt := Runtime{Store: st, Remote: fr, Now: func() time.Time { return baseTime }}

	_, err := Unbind(context.Background(), rt, "api", false)
	if !errors.Is(err, ErrWorktreeKept) {
		t.Fatalf("Unbind err = %v, want ErrWorktreeKept", err)
	}
	if got, want := err.Error(), "worktree on zen kept: uncommitted changes"; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
	if strings.Contains(err.Error(), "--force") || strings.Contains(err.Error(), "serve unbind") {
		t.Errorf("error %q carries the server's hints", err)
	}
}
