package relevo

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/view"
)

// remoteCode reports whether err is the server's own refusal for one code at
// one status.
func remoteCode(err error, status int, code remote.Code) bool {
	var httpErr *client.HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	return httpErr.Status == status && httpErr.Body.Code == code
}

// remoteNotFound reports whether a server answered 404.
func remoteNotFound(err error) bool {
	var httpErr *client.HTTPError
	return errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound
}

// chainServerStatus is `relevo status <chain>` for a chain that runs on a
// server: the chain's row is the server's view, and every member row stays
// this machine's own. A server this machine cannot read is reported on the
// row's detail rather than guessed at from the mirror.
func chainServerStatus(ctx context.Context, rt Runtime, c db.ChainRow) (view.Report, error) {
	bindings, err := rt.Store.List()
	if err != nil {
		return view.Report{}, err
	}
	rep, err := buildReport(ctx, rt, bindings)
	if err != nil {
		return view.Report{}, err
	}

	row := view.ChainRow(rt.Store, c)
	if v, gerr := chainGetView(ctx, rt, c); gerr != nil {
		row.Detail = fmt.Sprintf("server %s unreachable: %v", c.Server, gerr)
	} else {
		mirrored, merr := chainRowFromView(c, v, rt.Now().UTC())
		if merr != nil {
			return view.Report{}, merr
		}
		row = view.ChainRow(rt.Store, mirrored)
	}

	rows := []view.BindingStatus{row}
	for _, member := range view.MembersOf(c) {
		for _, b := range rep.Bindings {
			if b.Name == member {
				rows = append(rows, b)
				break
			}
		}
	}
	rep.Bindings = rows
	return rep, nil
}

// chainServerTrace is `show <chain> --trace` for a chain that runs on a
// server: the document is the server's own trace, decoded exactly as a local
// trace is. A 404 from a chain this machine already holds as over is not a
// missing trace: the server has released the chain, and the events this
// machine stored while mirroring it are the trace it has.
func chainServerTrace(ctx context.Context, rt Runtime, c db.ChainRow) (ChainTraceDoc, error) {
	v, err := chainGetView(ctx, rt, c)
	if err != nil {
		if remote.Is404(err) {
			if chainTerminalStatus(c.Status) {
				return chainStoredTrace(rt, c)
			}
			return ChainTraceDoc{}, fmt.Errorf("chain %s: %w", c.Name, store.ErrNotFound)
		}
		return ChainTraceDoc{}, err
	}
	doc := ChainTraceDoc{
		Name: c.Name, Status: chainOr(v.Status, c.Status), Phase: chainOr(v.Phase, c.Phase),
		Step: chainOr(v.Step, c.Step), Plan: chainIntOr(v.Plan, c.Plan),
		Plans: chainIntOr(v.Plans, c.Plans), Corrections: v.Corrections,
	}
	for _, r := range v.Trace {
		// A mirror whose row carries a workflow may still hold rows the
		// server wrote before its conversion: decode each row on its own,
		// exactly as a local trace does.
		ev, err := chainTraceEvent(r.Seq, r.TS, r.Phase, r.Step, r.Member, r.Round, r.Plan, r.Event, r.Action, r.Reason)
		if err != nil {
			return ChainTraceDoc{}, fmt.Errorf("chain %s: %w", c.Name, err)
		}
		doc.Events = append(doc.Events, ev)
	}
	return doc, nil
}

// chainServerWait is `relevo wait <chain>` for a chain that runs on a
// server. Each poll pulls the mirror unless the daemon is already doing it;
// the end is the mirror's own wait.
func chainServerWait(ctx context.Context, rt Runtime, name string, timeout, interval time.Duration, peek bool) (WaitResult, error) {
	if timeout <= 0 {
		return WaitResult{}, fmt.Errorf("wait: timeout must be positive")
	}
	if interval <= 0 {
		return WaitResult{}, fmt.Errorf("wait: interval must be positive")
	}

	start := rt.Now()
	for {
		if !chainDaemonRunning(rt) {
			c, err := rt.Store.Chain(name)
			if errors.Is(err, store.ErrNotFound) {
				return WaitResult{}, fmt.Errorf("chain %s: %w", name, store.ErrNotFound)
			}
			if err != nil {
				return WaitResult{}, err
			}
			if err := chainPullOne(ctx, rt, c); err != nil {
				return WaitResult{}, err
			}
		}
		c, err := rt.Store.Chain(name)
		if errors.Is(err, store.ErrNotFound) {
			return WaitResult{}, fmt.Errorf("chain %s: %w", name, store.ErrNotFound)
		}
		if err != nil {
			return WaitResult{}, err
		}
		if chain.Status(c.Status) != chain.StatusRunning {
			return waitChainEnd(ctx, rt, c, peek)
		}
		if rt.Now().Sub(start) >= timeout {
			return WaitResult{Code: WaitTimeout, Done: true}, nil
		}

		select {
		case <-ctx.Done():
			return WaitResult{}, ctx.Err()
		case <-time.After(interval):
		}
	}
}

// chainServerStop is `relevo stop <chain>` for a chain that runs on a server:
// the server stops it and answers what it did. A chain that is not running is
// the ordinary nothing-to-stop answer, except a halted one, which answers with
// its own refusal naming `relevo done`. That answer is built from the mirror's
// status rather than the server's, so a served chain reads as a local one does.
//
// A chain the server no longer holds has nothing a server could stop and is
// closed only by `relevo done`, so it answers with the halted refusal.
func chainServerStop(ctx context.Context, rt Runtime, c db.ChainRow) (StopResult, error) {
	if chain.GoneMirror(c) {
		return StopResult{}, chain.HaltedStop(c.Name)
	}
	if rt.Remote == nil {
		return StopResult{}, ErrRemoteUnavailable
	}
	resp, err := rt.Remote.ChainStop(ctx, c.Server, c.Name)
	if err != nil {
		if refused := unsettledFromWire(err, ErrChainUnsettled); refused != nil {
			return StopResult{}, refused
		}
		switch {
		case remoteCode(err, 409, remote.CodeNothingToStop):
			return StopResult{}, chainStoppedNothing(c)
		case remoteCode(err, 409, remote.CodeChainHalted):
			return StopResult{}, chain.HaltedStop(c.Name)
		case remote.Is404(err):
			// A mirror that already ended keeps an ended chain's answer; a
			// running one is halted in all but its row, which the next pull
			// writes.
			if c.Status == string(chain.StatusRunning) {
				return StopResult{}, chain.HaltedStop(c.Name)
			}
			return StopResult{}, chainStoppedNothing(c)
		}
		return StopResult{}, err
	}
	out := StopResult{Round: resp.Round, Action: resp.Action}
	if b, lerr := rt.Store.Load(chain.MemberName(c, c.AwaitingMember)); lerr == nil {
		out.Shape = b.Shape
	}
	return out, nil
}

// chainServerResume is `relevo chain --resume` for a chain that runs on a
// server: this machine's current settings, for every actor the resumed workflow
// can reach, replace the ones the chain has there, then the mirror is pulled so
// the answer is this machine's own view of the resumed chain. A chain the server
// still runs is the running refusal.
//
// The mirror's own queued end payload is confirmed once nothing here refuses any
// more, exactly as the local resume confirms it: a later wait or pull must not
// deliver the stale NEEDS YOU.
func chainServerResume(ctx context.Context, rt Runtime, c db.ChainRow, opts ResumeOptions) (ChainResult, error) {
	if rt.Remote == nil {
		return ChainResult{}, ErrRemoteUnavailable
	}
	req, err := chainServerResumeRequest(rt, c, opts)
	if err != nil {
		return ChainResult{}, err
	}
	who, err := rt.Remote.WhoAmI(ctx, c.Server)
	if err != nil {
		return ChainResult{}, err
	}
	if !remote.HasFeature(who, remote.FeatureChainSettings) {
		return ChainResult{}, NoChainSettingsError(c.Server)
	}
	if err := supersedeChainDelivery(rt, c); err != nil {
		return ChainResult{}, err
	}
	resumed, err := rt.Remote.ChainResume(ctx, c.Server, c.Name, req)
	if err != nil {
		return ChainResult{}, chainServerResumeError(c, err)
	}
	out, err := chainResultFromMirror(ctx, rt, c.Name)
	out.Notice = resumed.Notice
	return out, err
}

// chainServerResumeRequest is the resume this machine posts. The old flags
// travel as the workflow params they fill, so the server has one place to read
// them.
func chainServerResumeRequest(rt Runtime, c db.ChainRow, opts ResumeOptions) (remote.ChainResumeRequest, error) {
	fail := func(err error) (remote.ChainResumeRequest, error) { return remote.ChainResumeRequest{}, err }
	c, def, _, err := chainResumeWorkflowRow(rt, c)
	if err != nil {
		return fail(err)
	}
	def, params, err := chainResumeDefinition(rt, def, opts)
	if err != nil {
		return fail(err)
	}
	if err := chainResumeActorsExist(rt, c, def); err != nil {
		return fail(err)
	}
	members, err := chainMembersOf(rt, c.Name, def)
	if err != nil {
		return fail(err)
	}
	if err := chainPinsHaveMembers(c.Name, members, opts.Candidates); err != nil {
		return fail(err)
	}
	pins := chainPinsByActor(opts.Candidates, members)
	kept, _, err := chainKeptPins(rt, c)
	if err != nil {
		return fail(err)
	}
	rounds, err := buildChainRounds(rt, def, pins, kept)
	if err != nil {
		return fail(err)
	}
	if err := checkRoundsToSend(rounds, c.Repo); err != nil {
		return fail(err)
	}
	if err := checkWorkflowToSend(params, c.Repo); err != nil {
		return fail(err)
	}
	if err := checkBudgetsToSend(func(name string) string { return params[name] }, opts.Params, opts.MaxCorrections, opts.Regate); err != nil {
		return fail(err)
	}
	// Every server that takes a chain's settings keeps the links too.
	ids, err := chainServerBindingIDs(rt, chainServerPlan{def: def, origin: true})
	if err != nil {
		return fail(err)
	}
	return remote.ChainResumeRequest{
		Settings: rounds, Named: slices.Sorted(maps.Keys(pins)), From: opts.From, Params: params,
		ClientInstallation: ids.installation, ClientActorIDs: ids.byActor,
	}, nil
}

// chainServerResumeError is the server's refusal of a resume as the local resume
// would have refused.
func chainServerResumeError(c db.ChainRow, err error) error {
	switch {
	case remoteCode(err, 409, remote.CodeChainRunning):
		return fmt.Errorf("chain %s is running: %w", c.Name, ErrChainRunning)
	case remoteCode(err, 409, remote.CodeChainDone):
		return fmt.Errorf("chain %s is done: %w", c.Name, ErrChainDone)
	case remoteCode(err, 409, remote.CodeRoundOpen):
		return roundOpenFromWire(err)
	case remoteCode(err, 409, remote.CodeChainStillHalted):
		return chainStillHaltedFromWire(err)
	}
	if typed := chainServerCreateError(err); errors.Is(typed, resolve.ErrUnknownRole) {
		return fmt.Errorf("server %s: %w", c.Server, typed)
	}
	if typed, ok := chainSettingsRefused(err); ok {
		return typed
	}
	return err
}

// chainStillHaltedFromWire rebuilds the resume path's still-halted refusal from
// the server's 409 chain_still_halted, so the CLI answers refused with the
// halt's reason exactly as a local refusal does. Anything unparseable stays
// the server's error.
func chainStillHaltedFromWire(err error) error {
	var httpErr *client.HTTPError
	if !errors.As(err, &httpErr) {
		return err
	}
	return refusal.Classed(refusal.ErrRefused, httpErr.Body.Message)
}

// roundOpenFromWire rebuilds the send path's typed round-open refusal from the
// server's 409 round_open, so the CLI prints the conflict exactly as a local
// refusal does. The member and round are read back from the message
// RoundOpenError.Error formats, so the two must agree; anything unparseable
// stays the server's error.
func roundOpenFromWire(err error) error {
	var httpErr *client.HTTPError
	if !errors.As(err, &httpErr) {
		return err
	}
	msg := httpErr.Body.Message
	i := strings.Index(msg, ": round ")
	j := strings.Index(msg, " is still open")
	if i < 0 || j <= i {
		return err
	}
	round, perr := strconv.Atoi(strings.TrimSpace(msg[i+len(": round ") : j]))
	if perr != nil || round <= 0 {
		return err
	}
	return &RoundOpenError{Member: strings.TrimSpace(msg[:i]), Round: round}
}

// chainServerDone is `relevo done <chain>` for a chain that runs on a server:
// the server releases the chain, then each mirror member is released through
// the ordinary done. A 404 from the server means it already released the
// chain, and a server no longer in this machine's config has nothing this
// machine can release: either way the mirror is settled locally below.
func chainServerDone(ctx context.Context, rt Runtime, c db.ChainRow) (DoneResult, error) {
	chainView, err := chainServerRelease(ctx, rt, c)
	if err != nil {
		return DoneResult{}, err
	}

	row, err := rt.Store.Chain(c.Name)
	if err != nil {
		return DoneResult{}, err
	}
	var out DoneResult
	first := true
	for _, member := range view.MembersOf(row) {
		res, ok, derr := doneMember(ctx, rt, member)
		if derr != nil {
			return DoneResult{}, derr
		}
		if first && ok {
			out = res
			first = false
		}
	}
	if out.WorktreeKept == "" && chainView.WorktreeKept != "" {
		out.WorktreeKept = chainView.WorktreeKept
		out.KeptReason = "on " + c.Server + ": " + chainView.KeptReason
	}

	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		cur, err := tx.Chain(c.Name)
		if err != nil {
			return err
		}
		if cur.Status == string(chain.StatusDone) {
			return nil
		}
		return chainDoneRow(rt, tx, cur)
	}); err != nil {
		return DoneResult{}, err
	}
	return out, nil
}

// chainServerRelease has the server release the chain before the mirror
// settles, and returns the server's view of what it kept. A server that
// already released the chain, or that this machine no longer knows, has
// nothing to release: the empty view lets the mirror settle locally.
func chainServerRelease(ctx context.Context, rt Runtime, c db.ChainRow) (remote.ChainView, error) {
	if rt.Remote == nil {
		return remote.ChainView{}, chainServerWithoutClient(rt, c)
	}
	_, err := chainResultFromMirror(ctx, rt, c.Name)
	forgotten, err := chainServerForgotten(c, err)
	if err != nil && !remote.Is404(err) {
		return remote.ChainView{}, err
	}
	if forgotten {
		return remote.ChainView{}, nil
	}
	return chainServerPostDone(ctx, rt, c)
}

// chainServerWithoutClient decides a done on a machine with no remote client,
// which is every machine whose last server was retired. A chain whose server
// is still configured waits for the client key; one whose server is gone
// settles as a forgotten server's does.
func chainServerWithoutClient(rt Runtime, c db.ChainRow) error {
	if rt.Config == nil {
		return ErrRemoteUnavailable
	}
	body, ok, err := rt.Config.Body(config.Servers)
	if err != nil {
		return err
	}
	if ok {
		servers, err := remote.ParseServers(body)
		if err != nil {
			return err
		}
		if _, listed := servers[c.Server]; listed {
			return ErrRemoteUnavailable
		}
	}
	_, err = chainServerForgotten(c, client.ErrUnknownServer)
	return err
}

// chainServerPostDone asks the server to release the chain. A 404 is no
// error: the server already released it.
func chainServerPostDone(ctx context.Context, rt Runtime, c db.ChainRow) (remote.ChainView, error) {
	chainView, err := rt.Remote.ChainDone(ctx, c.Server, c.Name)
	if remoteCode(err, 409, remote.CodeChainRunning) {
		return remote.ChainView{}, fmt.Errorf("chain %s is running; relevo stop %s first: %w", c.Name, c.Name, ErrChainRunning)
	}
	if remoteCode(err, 409, remote.CodeRoundOpen) {
		return remote.ChainView{}, roundOpenFromWire(err)
	}
	if refused := unsettledFromWire(err, ErrChainUnsettled); refused != nil {
		return remote.ChainView{}, refused
	}
	if _, err = chainServerForgotten(c, err); err != nil && !remote.Is404(err) {
		return remote.ChainView{}, err
	}
	return chainView, nil
}

// chainServerForgotten reports whether err says c's server is no longer in
// this machine's config, in which case the chain settles locally: a retired
// server's chains could otherwise never be closed. The mirror's own status
// decides, since the server cannot be asked: a chain the mirror last saw
// running is refused, because its server may still be running it.
func chainServerForgotten(c db.ChainRow, err error) (bool, error) {
	if !errors.Is(err, client.ErrUnknownServer) {
		return false, err
	}
	if c.Status == string(chain.StatusRunning) {
		return false, fmt.Errorf("chain %s is running on %s, which is no longer a configured server; add the server back to stop it there: %w", c.Name, c.Server, ErrChainRunning)
	}
	return true, nil
}

// chainGetView reads a server chain's view, the read every server-chain read
// verb makes.
func chainGetView(ctx context.Context, rt Runtime, c db.ChainRow) (remote.ChainView, error) {
	if rt.Remote == nil {
		return remote.ChainView{}, ErrRemoteUnavailable
	}
	return rt.Remote.GetChain(ctx, c.Server, c.Name)
}

// chainResultFromMirror pulls the mirror once and answers with it, so the
// caller sees this machine's own record, not the server's raw view.
func chainResultFromMirror(ctx context.Context, rt Runtime, name string) (ChainResult, error) {
	c, err := rt.Store.Chain(name)
	if err != nil {
		return ChainResult{}, fmt.Errorf("chain %s: %w", name, err)
	}
	if err := chainPullOne(ctx, rt, c); err != nil {
		return ChainResult{}, err
	}
	row, err := rt.Store.Chain(name)
	if err != nil {
		return ChainResult{}, err
	}
	members, err := chainStoredMembersOf(rt, row)
	if err != nil {
		return ChainResult{}, err
	}
	return ChainResult{
		Chain: row, Members: members, Plans: row.Plans,
		Check: chain.BuilderCheck(members, row.Builder),
	}, nil
}

// chainStoredMembersOf loads the members a row names, skipping one that is
// gone: a released member is no error for a read verb.
func chainStoredMembersOf(rt Runtime, c db.ChainRow) ([]store.Binding, error) {
	out := make([]store.Binding, 0, len(view.MembersOf(c)))
	for _, name := range view.MembersOf(c) {
		b, err := rt.Store.Load(name)
		if memberGone(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

// chainDaemonRunning reports whether a daemon holds the store, which a wait
// reads to skip a pull the daemon is already making.
func chainDaemonRunning(rt Runtime) bool {
	running, err := rt.Store.DaemonRunning()
	return err == nil && running
}
