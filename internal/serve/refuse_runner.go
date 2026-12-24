package serve

import (
	"context"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/spawn"
)

// refuseStarts wraps base so every Start fails with a boundary-setup error
// carrying cause's text, while Alive, ExitCode, Kill and Rusage still delegate
// to base. It is how an owner whose temp directory cannot be trusted fails
// closed: the round halts NEEDS YOU instead of writing where something planted
// points.
func refuseStarts(base spawn.Runner, cause error) spawn.Runner {
	return refuseRunner{base: base, cause: cause}
}

type refuseRunner struct {
	base  spawn.Runner
	cause error
}

func (r refuseRunner) Start(context.Context, spawn.ProcSpec) (spawn.ProcHandle, error) {
	return spawn.ProcHandle{}, fmt.Errorf("%w: %w", spawn.ErrBoundarySetup, r.cause)
}

// Alive delegates to the base, nil-safe.
func (r refuseRunner) Alive(ctx context.Context, h spawn.ProcHandle) (bool, error) {
	if r.base == nil {
		return false, nil
	}
	return r.base.Alive(ctx, h)
}

// ExitCode delegates to the base, nil-safe.
func (r refuseRunner) ExitCode(ctx context.Context, h spawn.ProcHandle, logPath string) (int, bool) {
	if r.base == nil {
		return 0, false
	}
	return r.base.ExitCode(ctx, h, logPath)
}

// Kill delegates to the base, nil-safe.
func (r refuseRunner) Kill(ctx context.Context, h spawn.ProcHandle, streamPath string) error {
	if r.base == nil {
		return nil
	}
	return r.base.Kill(ctx, h, streamPath)
}

// Site delegates to the base, so a start that is refused is recorded like any other.
func (r refuseRunner) Site() string {
	if f, ok := r.base.(spawn.TokenFinder); ok {
		return f.Site()
	}
	return ""
}

// FindByToken delegates to the base.
func (r refuseRunner) FindByToken(ctx context.Context, q spawn.TokenQuery) (spawn.ProcHandle, bool, error) {
	if f, ok := r.base.(spawn.TokenFinder); ok {
		return f.FindByToken(ctx, q)
	}
	return spawn.ProcHandle{}, false, spawn.ErrRunnerUnknown
}

// Rusage delegates to the base, nil-safe.
func (r refuseRunner) Rusage(ctx context.Context, h spawn.ProcHandle, streamPath string) (spawn.ProcRusage, bool) {
	if r.base == nil {
		return spawn.ProcRusage{}, false
	}
	return r.base.Rusage(ctx, h, streamPath)
}
