package relevo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/housekeep"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/text"
)

// worktreeOutcome is what a teardown attempt decided. Exactly one of
// Removed, Kept, Gone is set, or none when the binding never had a worktree.
type worktreeOutcome struct {
	Removed string // worktree relevo removed, or ""
	Kept    string // worktree relevo left in place, or ""
	Reason  string // why it was kept; "" when nothing was kept
	Gone    string // recorded worktree whose directory no longer exists, or ""
}

// worktreeTeardown decides what to do with a binding's relevo-created
// worktree and reports what it did. It never returns an error: failing to
// remove a directory must not fail the unbind or the sweep that asked for it.
//
// The rules run in order, from "no worktree" to remove-when-clean; a dirty
// tree and a failed check are kept with the reason.
//
// worktreeTeardown never removes a branch; GC removes a relevo-created one
// once it is on a remote-tracking ref.
func worktreeTeardown(ctx context.Context, rt Runtime, b store.Binding, dryRun bool) worktreeOutcome {
	if b.Worktree == "" {
		return worktreeOutcome{}
	}
	if rt.Git == nil {
		return worktreeOutcome{Kept: b.Worktree, Reason: "git unavailable"}
	}

	// git classifies a chdir into a missing directory as a missing binary,
	// which is the wrong diagnosis; the caller knows the path and checks it first.
	if _, err := os.Stat(b.Worktree); errors.Is(err, os.ErrNotExist) {
		rt.Store.PruneWorktreeDirs()
		return worktreeOutcome{Gone: b.Worktree}
	}

	dirty, err := rt.Git.Dirty(ctx, b.Worktree)
	if err != nil {
		return worktreeOutcome{Kept: b.Worktree, Reason: "dirty check failed: " + text.Brief(err)}
	}
	if dirty {
		return worktreeOutcome{Kept: b.Worktree, Reason: "uncommitted changes"}
	}

	if dryRun {
		return worktreeOutcome{Removed: b.Worktree}
	}

	if err := rt.Git.RemoveWorktree(ctx, b.CWD, b.Worktree, false); err != nil {
		return worktreeOutcome{Kept: b.Worktree, Reason: text.Brief(err)}
	}
	rt.Store.PruneWorktreeDirs()
	return worktreeOutcome{Removed: b.Worktree}
}

// UnbindResult is what unbinding actually did. Exactly one of WorktreeRemoved,
// WorktreeKept, WorktreeGone is set, or none when the binding never had a
// worktree. A kept worktree still holds uncommitted work; the human decides.
type UnbindResult struct {
	Archived bool // true when the binding was archived rather than deleted
	// ServerNotReleased is true when the binding was archived or deleted
	// without asking its server. The server may still hold its copy, so a
	// later reader must not read the archive as a server-side release.
	ServerNotReleased bool
	WorktreeRemoved   string // worktree relevo removed, or ""
	WorktreeKept      string // worktree relevo refused to remove, or ""
	KeptReason        string // why it was kept; "" when nothing was kept
	WorktreeGone      string // recorded worktree whose directory no longer exists, or ""
	// KeptOn is the server holding the kept worktree, or "" when the kept
	// tree is local. A remote binding's worktree lives on its server alone.
	KeptOn string
	// ProcessStopped is the headless builder process relevo stopped, or 0.
	// ProcessErr names every process of the binding, of any kind, that could not be
	// stopped, with why; "" when there is none. Both zero for a binding between rounds.
	ProcessStopped int
	ProcessErr     string
}

// ErrWorktreeKept reports that unbind left the binding in place because its
// worktree was kept; force archives it anyway.
var ErrWorktreeKept = refusal.Sentinel("worktree kept")

// ErrForwardRunning reports that the binding's round is out on a burst node:
// the forward, not the binding list, owns that round, so releasing the record
// without force would leave the node running a round nobody can read back.
// Force releases it and the fan-out forgets the node's copy best-effort.
var ErrForwardRunning = refusal.Sentinel("round forwarded to a burst node")

func keptRefusal(name string, res UnbindResult) error {
	msg := fmt.Sprintf("binding %s kept: worktree %s kept (%s)", name, res.WorktreeKept, res.KeptReason)
	if res.ProcessStopped != 0 {
		msg += fmt.Sprintf("; its builder process (pid %d) was stopped", res.ProcessStopped)
	}
	return NewWorktreeKept(msg)
}

// askServerUnbind tells a remote binding's server to release it before
// anything local changes. A 404 is not a refusal: the server already
// considers it gone.
func askServerUnbind(ctx context.Context, rt Runtime, b store.Binding, force bool) (remote.UnbindResponse, error) {
	if rt.Remote == nil {
		return remote.UnbindResponse{}, ErrRemoteUnavailable
	}
	resp, uerr := rt.Remote.Unbind(ctx, b.Builder.Server, b.Name, force)
	if uerr == nil {
		return resp, nil
	}
	var httpErr *client.HTTPError
	if errors.As(uerr, &httpErr) {
		switch {
		case httpErr.Status == 404:
			return remote.UnbindResponse{}, nil
		case httpErr.Status == 409 && httpErr.Body.Code == remote.CodeWorktreeKept:
			reason := KeptReason(httpErr.Body.Message)

			return remote.UnbindResponse{}, newWorktreeKeptWithReason("worktree on "+b.Builder.Server+" kept: "+reason, reason)
		case httpErr.Status == 409 && httpErr.Body.Code == remote.CodeRoundOpen:
			message := strings.TrimSuffix(httpErr.Body.Message, ": "+ErrForwardRunning.Error())
			return remote.UnbindResponse{}, fmt.Errorf("%s: %s: %w", b.Builder.Server, message, ErrForwardRunning)
		}
	}
	if errors.Is(uerr, client.ErrUnreachable) {
		return remote.UnbindResponse{}, fmt.Errorf("%s unreachable: %w", b.Builder.Server, uerr)
	}
	return remote.UnbindResponse{}, fmt.Errorf("%s: %w", b.Builder.Server, uerr)
}

// reapSessions deletes the builder's session and everything already
// abandoned. The record is about to go, so nothing is saved and a failed
// delete only warns; only a stopped process is safe to reap, since a live
// one still holds its session.
func reapSessions(ctx context.Context, rt Runtime, b store.Binding, res UnbindResult) {
	if res.ProcessStopped != 0 && res.ProcessErr == "" {
		b = abandonSession(b)
	}
	for _, s := range b.AbandonedSessions {
		if rt.SessionReaper == nil {
			break
		}
		if err := rt.SessionReaper.DeleteSession(ctx, s); err != nil {
			slog.Warn("abandoned harness session not deleted", "binding", b.Name, "kind", s.Kind, "id", s.ID, "err", err)
		}
	}
}

// Unbind is UnbindWith without force: a kept worktree keeps the binding.
func Unbind(ctx context.Context, rt Runtime, name string, archive bool) (UnbindResult, error) {
	return UnbindWith(ctx, rt, name, archive, false)
}

// adoptServerOutcome carries a remote binding's answer into the result. A
// remote binding's worktree lives on its server alone, so a fully empty
// local outcome adopts the server's answer, kept tree included. A process the
// server could not stop is told of whatever the tree's answer is.
func adoptServerOutcome(res *UnbindResult, outcome worktreeOutcome, serverResp remote.UnbindResponse, server string) {
	if serverResp.ProcessErr != "" {
		failed := "on " + server + ": " + serverResp.ProcessErr
		if res.ProcessErr != "" {
			failed = res.ProcessErr + "; " + failed
		}
		res.ProcessErr = failed
	}
	if outcome != (worktreeOutcome{}) {
		return
	}
	res.WorktreeRemoved = serverResp.WorktreeRemoved
	res.WorktreeKept = serverResp.WorktreeKept
	res.KeptReason = serverResp.KeptReason
	res.WorktreeGone = serverResp.WorktreeGone
	if res.WorktreeKept != "" {
		res.KeptOn = server
	}
}

// UnbindWith clears away one binding's state. When archive is set the record
// is archived rather than deleted, freeing the name while its log and round
// files survive. A relevo-created worktree is removed when clean, never the
// branch; a kept worktree keeps the binding resumable with ErrWorktreeKept,
// and force archives or deletes it anyway.
func UnbindWith(ctx context.Context, rt Runtime, name string, archive, force bool) (UnbindResult, error) {
	return unbindWithLocal(ctx, rt, name, archive, force, false)
}

// unbindWithLocal is UnbindWith with a local-only mode for bindings whose
// server is gone: it skips the server release and runs the identical local
// steps, marking the result so the archive is never mistaken for a release.
func unbindWithLocal(ctx context.Context, rt Runtime, name string, archive, force, localOnly bool) (UnbindResult, error) {
	// A start that a dead relevo left is settled first, so that its process is the
	// one stopped here.
	if err := rt.Store.SettleRunners(); err != nil {
		return UnbindResult{}, err
	}
	b, err := rt.Store.Load(name)
	if err != nil {
		return UnbindResult{}, err
	}

	// A running chain owns its member's rounds: unbinding one would steal the
	// record the chain's next send needs. The refusal sits before every side
	// effect: a late one would stop a process and then keep the record.
	if err := chain.RefuseRunningMemberStore(rt.Store, name); err != nil {
		return UnbindResult{}, err
	}

	var serverResp remote.UnbindResponse
	if b.Builder.Remote() && !localOnly {
		var err error
		serverResp, err = askServerUnbind(ctx, rt, b, force)
		if err != nil {
			return UnbindResult{}, err
		}
	}

	// Before the stop, so that no tick in between starts a round the close owed.
	if err := endOwedSteps(rt, name); err != nil {
		return UnbindResult{}, err
	}

	var res UnbindResult
	// Stop a live headless round before touching its tree: a builder still
	// writing would dirty the worktree under judgment. A failed stop is
	// reported, never fatal.
	if pid, err := stopProcess(ctx, rt, b, "unbind"); err != nil {
		res.ProcessErr = fmt.Sprintf("pid %d: %v", pid, err)
	} else if pid != 0 {
		res.ProcessStopped = pid
	}

	if err := stopOthersFirst(ctx, rt, name); err != nil {
		return res, err
	}

	if b.Owner != "" && rt.KeepServed != nil {
		if err := rt.KeepServed(ctx, rt, b); err != nil {
			return res, err
		}
	}

	outcome := worktreeTeardown(ctx, rt, b, false)
	res.WorktreeRemoved = outcome.Removed
	res.WorktreeKept = outcome.Kept
	res.KeptReason = outcome.Reason
	res.WorktreeGone = outcome.Gone
	adoptServerOutcome(&res, outcome, serverResp, b.Builder.Server)

	// The guard sits before the session reaping so a kept binding stays
	// resumable with its sessions intact.
	if outcome.Kept != "" && !force {
		return res, keptRefusal(name, res)
	}

	reapSessions(ctx, rt, b, res)

	// A reader's throwaway worktree goes with the binding, before the record
	// is archived or deleted: the sweep can no longer resolve it afterwards.
	removeReaderScratch(ctx, rt, b, b.Round)
	housekeep.RemoveRoundTmp(HousekeepDeps(rt), b, b.Round)

	if err := removeRecord(ctx, rt, b, archive, &res); err != nil {
		return res, err
	}
	if localOnly && b.Builder.Remote() {
		res.ServerNotReleased = true
	}

	return res, nil
}

// stopOtherRunners stops a binding's gate, check and consults: they work in its tree too,
// and nothing names them once the record is gone. It returns what could not be stopped.
func stopOtherRunners(ctx context.Context, rt Runtime, running []store.Runner) []string {
	var failed []string
	for _, r := range running {
		if r.Part == store.PartRound {
			continue
		}
		if err := stopOtherRunner(ctx, rt, r); err != nil {
			failed = append(failed, fmt.Sprintf("%s pid %d: %v", r.Part, r.PID, err))
			continue
		}
		removeCheckTmp(rt, r.Unit)
	}
	return failed
}

// stopOthersFirst is stopOtherRunners outside the lock, as a stop can take seconds and
// the tree is judged after it. removeRecord asks again and reports what is left.
func stopOthersFirst(ctx context.Context, rt Runtime, name string) error {
	var running []store.Runner
	if err := rt.Store.WithLock(func(tx *store.Tx) (err error) {
		running, err = tx.RunnersRunning(name)
		return err
	}); err != nil {
		return err
	}
	for _, text := range stopOtherRunners(ctx, rt, running) {
		slog.Warn("a process of an unbound binding is not stopped yet", "binding", name, "process", text)
	}
	return nil
}

func stopOtherRunner(ctx context.Context, rt Runtime, r store.Runner) error {
	if rt.Runner == nil {
		return spawn.ErrRunnerUnavailable
	}
	h := spawn.ProcHandle{PID: r.PID, StartedAt: time.Unix(r.StartedAt, 0)}
	alive, err := rt.Runner.Alive(ctx, h)
	if err != nil {
		return err
	}
	if alive {
		if err := rt.Runner.Kill(ctx, h, r.Log); err != nil {
			return err
		}
	}
	if r.Unit == "" {
		return nil
	}
	// What the process started may be in its scope still.
	_, err = endScope(ctx, rt, r.Unit)
	return err
}

// removeRecord archives or deletes the binding. The daemon may have started its round
// again since b's process was stopped, as it does for one that is found dead, or a gate:
// no process outlives the record that names it, so those are stopped under the same lock.
func removeRecord(ctx context.Context, rt Runtime, b store.Binding, archive bool, res *UnbindResult) error {
	return rt.Store.WithLock(func(tx *store.Tx) error {
		running, err := tx.RunnersRunning(b.Name)
		if err != nil {
			return err
		}
		failed := stopOtherRunners(ctx, rt, running)
		if now, err := tx.Load(b.Name); err == nil && now.Builder.PID != 0 && handleOf(now.Builder) != handleOf(b.Builder) {
			if pid, err := stopProcess(ctx, rt, now, "unbind"); err != nil {
				failed = append(failed, fmt.Sprintf("pid %d: %v", pid, err))
			} else if pid != 0 {
				res.ProcessStopped = pid
			}
		}
		// Unbinding is how a human ends such a start, so it is reported and not refused.
		if r := tx.Unsettled(b.Name); r != nil {
			failed = append(failed, unsettledFact(*r))
		}
		if res.ProcessErr != "" {
			failed = append([]string{res.ProcessErr}, failed...)
		}
		res.ProcessErr = strings.Join(failed, "; ")
		if !archive {
			return tx.Delete(b.Name)
		}
		_, err = tx.Archive(b.Name)
		res.Archived = err == nil
		return err
	})
}

// SanitizeName coerces a directory name into relevo's binding-name rule.
func SanitizeName(s string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			sb.WriteRune(r)
		default:
			sb.WriteRune('-')
		}
	}

	out := strings.Trim(sb.String(), "-")
	if out == "" {
		return "relevo"
	}
	if out[0] < 'a' || out[0] > 'z' {
		out = "b" + out
	}
	if len(out) > store.MaxAgentNameLen {
		out = out[:store.MaxAgentNameLen]
	}

	return out
}

func baseName(path string) string {
	trimmed := strings.TrimRight(path, "/")
	if i := strings.LastIndex(trimmed, "/"); i >= 0 {
		return trimmed[i+1:]
	}
	return trimmed
}
