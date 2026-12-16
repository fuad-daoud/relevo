package serve

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/spawn"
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
