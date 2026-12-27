package relevo

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// collectEvery is how often a server is asked for rounds it still keeps when no round of
// it has just closed.
const collectEvery = time.Minute

// collectLoop collects from each server beside the daemon's ticks: a large file on a slow
// line must hold up neither another server nor the next report. A server has one pass at
// a time.
type collectLoop struct {
	mu   sync.Mutex
	busy map[string]bool
	last map[string]time.Time
	// failed is what the last pass over a server ended with, if it failed.
	failed map[string]string
	wg     sync.WaitGroup
}

// begin starts a pass over every server that is due. closed are the servers a round has
// just been brought home from.
func (l *collectLoop) begin(ctx context.Context, rt Runtime, closed map[string]bool, pass func(context.Context, Runtime, string) (int, error)) {
	if rt.Remote == nil {
		return
	}
	servers, err := collectFrom(rt)
	if err != nil {
		slog.Warn("list the servers to collect from", "err", err)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := rt.Now()
	for _, server := range servers {
		if l.busy[server] || !closed[server] && now.Sub(l.last[server]) < collectEvery {
			continue
		}
		delete(closed, server)
		if l.busy == nil {
			l.busy, l.last = map[string]bool{}, map[string]time.Time{}
		}
		l.busy[server], l.last[server] = true, now
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			defer l.finished(server)
			n, err := pass(ctx, rt, server)
			switch news := l.news(server, err); {
			case err != nil && (news || n > 0):
				slog.Warn("collect rounds", "server", server, "collected", n, "err", err)
			case err == nil && n > 0:
				slog.Info("collected rounds", "server", server, "rounds", n)
			}
		}()
	}
}

// news notes what a pass over server ended with, and reports whether that differs from the
// pass before. A problem that stays, as of a server that is switched off, would fill the log.
func (l *collectLoop) news(server string, err error) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	was := l.failed[server]
	if err == nil {
		delete(l.failed, server)
		return was != ""
	}
	if l.failed == nil {
		l.failed = map[string]string{}
	}
	l.failed[server] = err.Error()
	return was != err.Error()
}

// collectFrom returns every server that ran rounds for this machine, and every configured
// one: its admin can give a machine the rounds of a lost one.
func collectFrom(rt Runtime) ([]string, error) {
	servers, err := rt.Store.CollectServers()
	if err != nil || rt.Config == nil {
		return servers, err
	}
	body, ok, err := rt.Config.Body(config.Servers)
	if err != nil || !ok {
		return servers, err
	}
	configured, err := remote.ParseServers(body)
	if err != nil {
		return servers, err
	}
	servers = slices.AppendSeq(servers, maps.Keys(configured))
	slices.Sort(servers)
	return slices.Compact(servers), nil
}

func (l *collectLoop) finished(server string) {
	if r := recover(); r != nil {
		slog.Error("collecting rounds panicked", "server", server, "panic", r)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.busy, server)
}

// unsettledGrace is how long a closed round may still be written to before a person is
// told: long enough for a gate or a check that still runs after the close.
const unsettledGrace = 24 * time.Hour

// uncollected are the problems worth a person's eye: a server that cannot be asked is
// one for as long as an open round gets before its binding says so.
func uncollected(rt Runtime) ([]store.CollectProblem, error) {
	if rt.Remote == nil {
		return nil, nil
	}
	all, err := rt.Store.CollectProblems()
	if err != nil {
		return nil, err
	}
	used, err := rt.Store.CollectServers()
	if err != nil {
		return nil, err
	}
	var out []store.CollectProblem
	for _, p := range all {
		if p.Round == 0 && !slices.Contains(used, p.Server) {
			continue // it may have nothing for this machine, which never used it
		}
		var grace time.Duration
		switch {
		case p.Unsettled:
			grace = unsettledGrace
		case p.Round == 0:
			grace = unreachableGrace
		}
		if rt.Now().Sub(p.Since) >= grace {
			out = append(out, p)
		}
	}
	return out, nil
}
