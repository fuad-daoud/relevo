package main

import (
	"context"

	"github.com/fuad-daoud/relevo/internal/mcp"
)

// daemonVerbs looks for the daemon around every tool call. The server lives as
// long as its session, so the look its own start took says nothing about a call
// made hours later, and a call that stores work needs a daemon to act on it.
type daemonVerbs struct {
	mcp.Verbs
	ensure func()
}

func (v *daemonVerbs) Status(ctx context.Context, session string, a mcp.StatusArgs) (any, error) {
	defer v.ensure()
	return v.Verbs.Status(ctx, session, a)
}

func (v *daemonVerbs) Send(ctx context.Context, session string, a mcp.SendArgs) (any, error) {
	defer v.ensure()
	return v.Verbs.Send(ctx, session, a)
}

func (v *daemonVerbs) Done(ctx context.Context, session string, a mcp.DoneArgs) (any, error) {
	defer v.ensure()
	return v.Verbs.Done(ctx, session, a)
}

func (v *daemonVerbs) Show(ctx context.Context, session string, a mcp.ShowArgs) (any, error) {
	defer v.ensure()
	return v.Verbs.Show(ctx, session, a)
}

func (v *daemonVerbs) Gate(ctx context.Context, session string, a mcp.GateArgs) (any, error) {
	defer v.ensure()
	return v.Verbs.Gate(ctx, session, a)
}

// Wait waits for what only the daemon does, so it keeps looking for one.
func (v *daemonVerbs) Wait(ctx context.Context, session string, a mcp.WaitArgs) (any, error) {
	v.ensure()
	defer keepDaemon(ctx, v.ensure, daemonKeepEvery)()
	return v.Verbs.Wait(ctx, session, a)
}
