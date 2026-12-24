package launch

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
)

// askAgainAfter is how long a start nobody could tell about is left alone. The daemon
// takes the lock several times a second, and looking costs a pass over every process.
const askAgainAfter = 30 * time.Second

// settler settles the starts of one store. It is only called under the state lock.
type settler struct {
	runner spawn.Runner
	now    func() time.Time
	// asked is when a start was last looked for in vain, by its token.
	asked map[spawn.Token]time.Time
}

// SettleWith makes every lock of st settle first what a dead relevo left. It has to be
// called for every store that bindings are changed through.
func SettleWith(st *store.Store, runner spawn.Runner, now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	s := &settler{runner: runner, now: now, asked: map[spawn.Token]time.Time{}}
	st.SetRunnerSettler(s.settle)
}

func (s *settler) settle(tx *store.Tx, open []store.Runner) []store.Runner {
	var left []store.Runner
	for _, r := range open {
		if at, ok := s.asked[r.Token]; ok && s.now().Sub(at) < askAgainAfter {
			left = append(left, r)
			continue
		}
		// Not the caller's context: a command that gave up must not cut this in half.
		if err := s.one(context.Background(), tx, r); err != nil {
			s.asked[r.Token] = s.now()
			slog.Warn("a start is not settled", "name", r.Name(), "part", r.Part, "round", r.Round, "err", err)
			left = append(left, r)
			continue
		}
		delete(s.asked, r.Token)
	}
	return left
}

func (s *settler) one(ctx context.Context, tx *store.Tx, r store.Runner) error {
	if s.runner == nil {
		return spawn.ErrRunnerUnavailable
	}
	h, running, err := s.look(ctx, r)
	if err != nil {
		orphaned, oerr := tx.RunnerOrphaned(r)
		if oerr != nil || !orphaned {
			return errors.Join(err, oerr)
		}
		// Its binding was taken away by somebody who was told that it may run.
		slog.Warn("giving up on a start whose binding is gone", "name", r.Name(), "part", r.Part, "err", err)
		return tx.RunnerGone(r)
	}
	if !running && r.PID == 0 && !left(tx, r) {
		slog.Info("a start came to nothing", "name", r.Name(), "part", r.Part, "round", r.Round)
		return tx.RunnerGone(r)
	}
	err = tx.RunnerAdopt(r, h.PID, h.StartedAt.Unix())
	if !errors.Is(err, store.ErrStartOutdated) {
		if err == nil {
			slog.Info("a start was saved for a relevo that died", "name", r.Name(), "part", r.Part, "round", r.Round, "running", running)
		}
		return err
	}
	if running {
		slog.Info("stopping a process whose binding has moved on", "name", r.Name(), "part", r.Part, "round", r.Round, "pid", h.PID)
		if err := s.runner.Kill(ctx, h, r.Log); err != nil {
			return err
		}
	}
	return tx.RunnerGone(r)
}

// look finds the process of a start. For one that ended it returns a handle no process
// has, so that the round is closed, or started again, as one whose runner is gone.
func (s *settler) look(ctx context.Context, r store.Runner) (spawn.ProcHandle, bool, error) {
	if r.PID != 0 {
		h := spawn.ProcHandle{PID: r.PID, StartedAt: time.Unix(r.StartedAt, 0)}
		alive, err := s.runner.Alive(ctx, h)
		return h, alive, err
	}
	f, ok := s.runner.(spawn.TokenFinder)
	if !ok {
		return spawn.ProcHandle{}, false, spawn.ErrRunnerUnknown
	}
	h, found, err := f.FindByToken(ctx, spawn.TokenQuery{Token: r.Token, Unit: r.Unit, Site: r.Site})
	if err != nil || found {
		return h, found, err
	}
	return spawn.ProcHandle{PID: spawn.EndedPID, StartedAt: r.At}, false, nil
}

// left reports whether a process that no longer runs was there: its supervisor ends
// what it writes with the exit code, and a round has its report and its marker.
func left(tx *store.Tx, r store.Runner) bool {
	if sizeOf(r.Log) > r.LogSize {
		return true
	}
	if r.Part != store.PartRound {
		return false
	}
	report, done := tx.RoundEndPaths(r.Name(), r.Round)
	return exists(report) || exists(done)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
