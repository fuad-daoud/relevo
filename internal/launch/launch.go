// Package launch starts the processes of a round. It records each one before it exists
// and settles what a relevo that died in between left: the process goes on as if the
// start had been saved, or it is certain that there is none.
package launch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
)

// ErrNotRecorded marks a start that was refused because it could not be recorded. No
// process was made, and the candidate is not to blame.
var ErrNotRecorded = errors.New("the start could not be recorded")

// Intent is what the caller saves once the process runs: the binding with the entries
// for its log, or one check of a chain. It goes into the record of the start, so that
// another relevo can save it when the caller no longer does.
type Intent struct {
	// Part is one of the store's Part values.
	Part    string
	Binding store.Binding
	Entries []store.LogEntry

	// Chain and Check are set for a chain's check, in place of Binding.
	Chain string
	Check *db.ChainCheckRow
}

// Starter makes the recorded starts of one runtime.
type Starter struct {
	Runner spawn.Runner
	Now    func() time.Time
	// Tx is the state lock the caller holds until it has saved what it intends to.
	Tx *store.Tx
}

// Start records spec's process, commits that, starts it, and records its pid. A start
// that fails leaves no record and no process.
func (s Starter) Start(ctx context.Context, spec spawn.ProcSpec, in Intent) (spawn.ProcHandle, error) {
	if s.Tx == nil {
		return spawn.ProcHandle{}, fmt.Errorf("%w: the caller holds no lock", ErrNotRecorded)
	}
	token, err := spawn.NewToken()
	if err != nil {
		return spawn.ProcHandle{}, fmt.Errorf("%w: %w", ErrNotRecorded, err)
	}
	start := store.RunnerStart{
		Part: in.Part, Token: token, Log: spec.StreamPath, LogSize: sizeOf(spec.StreamPath),
		At: s.Now().UTC(), Entries: in.Entries, Chain: in.Chain, Check: in.Check,
	}
	if in.Check == nil {
		start.Binding = &in.Binding
	}
	if spec.Scope != nil {
		start.Unit = spec.Scope.Unit
	}
	if f, ok := s.Runner.(spawn.TokenFinder); ok {
		start.Site = f.Site()
	}
	r, err := s.Tx.RunnerStarting(start)
	if err != nil {
		return spawn.ProcHandle{}, refused(err)
	}

	spec.Token = token
	h, err := s.Runner.Start(ctx, spec)
	if err != nil {
		if gerr := s.Tx.RunnerGone(r); gerr != nil {
			// The record says "starting" and nothing runs, which the next command finds out.
			slog.Warn("the record of a failed start stays", "name", r.Name(), "part", r.Part, "err", gerr)
		}
		return spawn.ProcHandle{}, err
	}
	if err := s.Tx.RunnerRunning(r, h.PID, h.StartedAt.Unix()); err != nil {
		// The process runs, and its token is recorded. The pid follows with the caller's save.
		slog.Warn("the pid of a started process is not recorded yet", "name", r.Name(), "part", r.Part, "err", err)
	}
	return h, nil
}

func refused(err error) error {
	if errors.Is(err, db.ErrRunnerOpen) {
		return fmt.Errorf("%w: an earlier start may still run, and relevo cannot tell: %w", ErrNotRecorded, err)
	}
	return fmt.Errorf("%w: %w", ErrNotRecorded, err)
}

func sizeOf(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}
