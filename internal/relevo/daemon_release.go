package relevo

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/fuad-daoud/relevo/internal/release"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/store"
)

// The daemon's release and remote legs: the release check Tick runs last and
// the prefetch the per-binding pass reads before it locks.

// releaseRetryAfter is how long a failed release fetch is left alone before the
// daemon tries again: an endpoint that is down is asked once an hour, not once
// a tick.
const releaseRetryAfter = time.Hour

// refreshRelease refreshes the day-cached answer to "is a newer relevo out?".
// It runs after everything else Tick does and never before it: no reconcile
// decision may wait on a release check.
//
// The common path is one small file read, so a 2s tick stays cheap. Every
// failure is swallowed and logged at debug: an offline machine saves nothing,
// writes no wrong answer, and waits out a one-hour backoff before trying again.
func (d *Daemon) refreshRelease(ctx context.Context) {
	if d.rt.Fetcher == nil {
		return
	}

	now := time.Now
	if d.rt.Now != nil {
		now = d.rt.Now
	}

	if now().Before(d.releaseRetryAt) {
		return
	}

	// The cache lives in the machine database's kv row "release-check",
	// reached through the runtime's own store, so the release check adds no
	// connection of its own.
	mdb, err := d.rt.Store.DB()
	if err != nil {
		slog.Debug("release check: no database", "err", err)
		return
	}

	cached, ok, err := release.Load(mdb)
	if err != nil {
		slog.Debug("release check: read cache", "err", err)
		return
	}
	if !release.Stale(cached, ok, now(), release.TTL) {
		return
	}

	tag, err := d.rt.Fetcher.Latest(ctx)
	if err != nil {
		// Save nothing: a wrong or empty answer in the cache would read as
		// truth for a whole day. The next attempt waits out the backoff.
		d.releaseRetryAt = now().Add(releaseRetryAfter)
		slog.Debug("release check: fetch", "err", err)
		return
	}

	if err := release.Save(mdb, release.Cache{
		Latest:    tag,
		CheckedAt: now(),
		Source:    release.Source(),
	}); err != nil {
		slog.Debug("release check: save cache", "err", err)
		return
	}
	d.releaseRetryAt = time.Time{}
}

// prefetchRemote reads what a remote binding's next reconcile needs from the
// server, before tickOne takes the state lock. It returns nil when the binding
// cannot be loaded or is not a live remote binding; a failed server read
// travels in the fetch's Err and is classified by the apply half. It runs
// inside tickOne's deferred recover, so a panic in the fetch is contained
// there.
//
// The binding is the caller's tick snapshot rather than a fresh load: a
// concurrent pause or unbind of a remote binding costs one wasted fetch, which
// the apply half discards against the binding it reads under the lock, and
// the saved load was most of the tick's per-binding cost.
func (d *Daemon) prefetchRemote(ctx context.Context, b store.Binding, gen uint64) *remoteFetch {
	if d.rt.Remote == nil {
		return nil
	}
	if !readsServer(b) {
		return nil
	}
	server := b.Builder.Server
	if d.backoff.skip(server) {
		f := skippedFetch(b)
		// A skip means an armed episode, so the backoff holds the start the
		// apply half stamps.
		f.EpisodeStart = d.backoff.episodeStart(server)
		return f
	}
	if d.backoff.countedIn(server, gen) || !d.probes(b) {
		// This generation already counted this server's failure, or the server
		// is failing and another binding holds its next dial. The binding is
		// left as it is, so one slow tick counts once and none is halted on the
		// tick whose probe may find the server back.
		f := skippedFetch(b)
		f.Unconfirmed = true
		return f
	}
	// Taken before the read, so a read that panics still uses up its turn.
	d.takeTurn(b)
	started := time.Now()
	f := fetchRemoteWithin(ctx, d.rt, b, prefetchDeadline)
	elapsed := time.Since(started)
	if f.Err == nil || !serverUnreachable(f.Err) {
		// A live answer -- a view or a per-binding refusal -- proves the
		// server is up, so it clears the consecutive-failure memory.
		if rep := d.backoff.recordSuccess(server); rep.ended {
			slog.Info(fmt.Sprintf("%s reachable", server), "server", server,
				"duration", rep.end.Sub(rep.start).Truncate(time.Second), "err", rep.opening)
		}
		return &f
	}
	rep := d.backoff.recordFailure(server, f.Err, gen)
	switch {
	case rep.confirmed:
		// Count and span confirmed the episode: one WARN per server, while
		// every binding's own line drops to the apply half's DEBUG.
		f.EpisodeStart = rep.start
		slog.Warn(fmt.Sprintf("%s unreachable", server), "server", server, "err", rep.opening)
	case rep.inEpisode:
		// A probe that finds the episode still armed rejoins it: the binding
		// keeps the episode's start, so the halt still fires for the prober.
		f.EpisodeStart = rep.start
		slog.Debug(fmt.Sprintf("%s unreachable", server),
			"server", server, "binding", b.Name, "duration", elapsed, "err", f.Err)
	default:
		f.Unconfirmed = true
		slog.Info("remote prefetch failed", "server", server, "binding", b.Name,
			"duration", elapsed, "http_response", client.GotResponse(f.Err), "err", f.Err)
	}
	return &f
}

// readsServer reports whether a tick reads b from its server.
func readsServer(b store.Binding) bool {
	return b.Builder.Remote() && b.State != store.StateDone && b.State != store.StatePaused &&
		store.KnownState(b.State) && b.Format <= store.BindingFormat
}

// liveRemoteNames groups the bindings a tick reads remotely by their server.
func liveRemoteNames(bindings []store.Binding) map[string][]string {
	names := map[string][]string{}
	for _, b := range bindings {
		if readsServer(b) {
			names[b.Builder.Server] = append(names[b.Builder.Server], b.Name)
		}
	}
	return names
}

// nextGen starts a tick's generation over its binding snapshot.
func (d *Daemon) nextGen(bindings []store.Binding) uint64 {
	d.tickGen++
	d.remoteNames = liveRemoteNames(bindings)
	return d.tickGen
}

// probes reports whether b may dial its server now. Every binding may while
// the server is trusted. While it is failing -- suspected, or declared and past
// its backoff window -- the one dial goes to the binding after the one whose
// dial failed last, so a binding whose own read is slow cannot speak for its
// server twice in a row while it has siblings.
func (d *Daemon) probes(b store.Binding) bool {
	server := b.Builder.Server
	names := d.remoteNames[server]
	if len(names) == 0 || !d.backoff.failing(server) {
		return true
	}
	return nameAfter(names, d.lastDial[server]) == b.Name
}

func (d *Daemon) takeTurn(b store.Binding) {
	if d.lastDial == nil {
		d.lastDial = map[string]string{}
	}
	d.lastDial[b.Builder.Server] = b.Name
}

// nameAfter returns the name that follows last in name order, wrapping to the
// first. It compares names rather than positions, so the turn holds when last
// has left names or others have joined since. names must not be empty.
func nameAfter(names []string, last string) string {
	first, next := names[0], ""
	for _, n := range names {
		first = min(first, n)
		if n > last && (next == "" || n < next) {
			next = n
		}
	}
	if next == "" {
		return first
	}
	return next
}
