package serve

import (
	"context"
	"crypto/ed25519"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
)

// stubRunner is a base spawn.Runner whose every observation is a distinct
// sentinel, so a wrapper that delegates can be told from one that returns a
// zero value. Start counts its calls and never runs anything.
type stubRunner struct {
	started  int
	alive    bool
	exit     int
	exitOK   bool
	killErr  error
	rusage   spawn.ProcRusage
	rusageOK bool
}

func (r *stubRunner) Start(context.Context, spawn.ProcSpec) (spawn.ProcHandle, error) {
	r.started++
	return spawn.ProcHandle{PID: 7}, nil
}

func (r *stubRunner) Alive(context.Context, spawn.ProcHandle) (bool, error) { return r.alive, nil }

func (r *stubRunner) ExitCode(context.Context, spawn.ProcHandle, string) (int, bool) {
	return r.exit, r.exitOK
}

func (r *stubRunner) Kill(context.Context, spawn.ProcHandle, string) error { return r.killErr }

func (r *stubRunner) Rusage(context.Context, spawn.ProcHandle, string) (spawn.ProcRusage, bool) {
	return r.rusage, r.rusageOK
}

// findingRunner is a stubRunner that also knows what runs on this host.
type findingRunner struct {
	stubRunner
	found bool
}

func (r *findingRunner) Site() string { return "this host" }

func (r *findingRunner) FindByToken(context.Context, spawn.TokenQuery) (spawn.ProcHandle, bool, error) {
	return spawn.ProcHandle{PID: 9}, r.found, nil
}

// TestRefuseRunnerFindsWhatTheBaseStarted covers a start from before the host began to
// refuse them. A base that cannot find one leaves it unknown, never "not running".
func TestRefuseRunnerFindsWhatTheBaseStarted(t *testing.T) {
	ctx := context.Background()
	f, ok := refuseStarts(&findingRunner{found: true}, errors.New("cause")).(spawn.TokenFinder)
	if !ok {
		t.Fatal("a refusing runner cannot find a process")
	}
	if h, found, err := f.FindByToken(ctx, spawn.TokenQuery{}); err != nil || !found || h.PID != 9 || f.Site() != "this host" {
		t.Errorf("FindByToken = %+v, %t, %v at %q, want the base's answer", h, found, err, f.Site())
	}
	for _, base := range []spawn.Runner{nil, &stubRunner{}} {
		f := refuseStarts(base, errors.New("cause")).(spawn.TokenFinder)
		if _, found, err := f.FindByToken(ctx, spawn.TokenQuery{}); found || !errors.Is(err, spawn.ErrRunnerUnknown) || f.Site() != "" {
			t.Errorf("FindByToken over %T = %t, %v, want unknown", base, found, err)
		}
	}
}

// TestAnOwnersStoreSettlesItsStarts pins that the server looks for what its predecessor
// may have started, for the owner the round belongs to.
func TestAnOwnersStoreSettlesItsStarts(t *testing.T) {
	runner := &findingRunner{found: true}
	root := t.TempDir()
	s, err := New(Config{DB: testServeDB(t), Root: root, Runner: runner, Audiences: []string{testAudience}})
	if err != nil {
		t.Fatal(err)
	}
	dir, ok := remote.IDOf(make(ed25519.PublicKey, ed25519.PublicKeySize)).Dir()
	if !ok {
		t.Fatal("no directory for the owner")
	}
	st := s.ownerStore(filepath.Join(root, "bindings", dir))
	b := store.Binding{Name: "api", Owner: st.Owner(), CWD: t.TempDir(), Round: 1, State: store.StateActive}
	if err := st.Save(b); err != nil {
		t.Fatal(err)
	}
	if err := st.WithLock(func(tx *store.Tx) error {
		_, err := tx.RunnerStarting(store.RunnerStart{Part: store.PartRound, Token: "t", Binding: &b})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SettleRunners(); err != nil {
		t.Fatal(err)
	}
	if b, err := st.Load("api"); err != nil || b.Builder.PID != 9 {
		t.Errorf("pid = %d, %v, want the 9 that was found", b.Builder.PID, err)
	}
}

// TestRefuseRunnerFailsStartAndDelegates pins refuseStarts: every Start is a
// boundary-setup refusal carrying the cause's text and never reaches the base,
// while Alive, ExitCode, Kill and Rusage still delegate the base's answers.
func TestRefuseRunnerFailsStartAndDelegates(t *testing.T) {
	ctx := context.Background()
	cause := errors.New("no boundary runner on this host")
	base := &stubRunner{
		alive:    true,
		exit:     3,
		exitOK:   true,
		killErr:  errors.New("kill failed"),
		rusage:   spawn.ProcRusage{CPUMS: 11, PeakMemBytes: 22},
		rusageOK: true,
	}
	r := refuseStarts(base, cause)

	_, serr := r.Start(ctx, spawn.ProcSpec{})
	if !errors.Is(serr, spawn.ErrBoundarySetup) {
		t.Fatalf("Start = %v, want it to wrap spawn.ErrBoundarySetup", serr)
	}
	if !strings.Contains(serr.Error(), cause.Error()) {
		t.Errorf("Start error = %q, want it to carry %q", serr, cause)
	}
	// The owner reads this text when the round halts.
	if want := "the client's temp folder could not be set up: "; !strings.HasPrefix(serr.Error(), want) {
		t.Errorf("Start error = %q, want it to start with %q", serr, want)
	}
	if base.started != 0 {
		t.Errorf("Start reached the base %d times, want 0", base.started)
	}

	if alive, err := r.Alive(ctx, spawn.ProcHandle{}); err != nil || !alive {
		t.Errorf("Alive = (%v, %v), want (true, nil)", alive, err)
	}
	if code, ok := r.ExitCode(ctx, spawn.ProcHandle{}, "log"); code != 3 || !ok {
		t.Errorf("ExitCode = (%d, %v), want (3, true)", code, ok)
	}
	if err := r.Kill(ctx, spawn.ProcHandle{}, "stream"); err == nil || err.Error() != "kill failed" {
		t.Errorf("Kill = %v, want the base's error", err)
	}
	if ru, ok := r.Rusage(ctx, spawn.ProcHandle{}, "stream"); !ok || ru.CPUMS != 11 || ru.PeakMemBytes != 22 {
		t.Errorf("Rusage = (%+v, %v), want the base's rusage", ru, ok)
	}
}

// TestRefuseRunnerNilBaseIsInert pins the nil-safe half: a refusal with no base
// still refuses Start and answers every observation with its zero value rather
// than panicking.
func TestRefuseRunnerNilBaseIsInert(t *testing.T) {
	ctx := context.Background()
	r := refuseStarts(nil, errors.New("cause"))

	if _, err := r.Start(ctx, spawn.ProcSpec{}); !errors.Is(err, spawn.ErrBoundarySetup) {
		t.Errorf("Start = %v, want a boundary-setup refusal", err)
	}
	if alive, err := r.Alive(ctx, spawn.ProcHandle{}); alive || err != nil {
		t.Errorf("Alive = (%v, %v), want (false, nil)", alive, err)
	}
	if code, ok := r.ExitCode(ctx, spawn.ProcHandle{}, "log"); code != 0 || ok {
		t.Errorf("ExitCode = (%d, %v), want (0, false)", code, ok)
	}
	if err := r.Kill(ctx, spawn.ProcHandle{}, "stream"); err != nil {
		t.Errorf("Kill = %v, want nil", err)
	}
	if ru, ok := r.Rusage(ctx, spawn.ProcHandle{}, "stream"); ok || ru != (spawn.ProcRusage{}) {
		t.Errorf("Rusage = (%+v, %v), want (zero, false)", ru, ok)
	}
}
