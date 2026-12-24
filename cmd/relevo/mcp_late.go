package main

import (
	"context"
	"errors"
	"sync"

	"github.com/fuad-daoud/relevo/internal/mcp"
)

// openedTools are the tools over the stores.
type openedTools struct {
	verbs  mcp.Verbs
	notice func() string
}

// lateTools opens the tools with the first call that finds the data converted. Until then
// each call is told what to do. Calls run beside each other, hence the lock.
type lateTools struct {
	needed func() (bool, error)
	open   func() (openedTools, error)

	mu     sync.Mutex
	opened *openedTools
}

var errToolsNotYet = errors.New("relevo did nothing: the data on this machine is from an older relevo and is being converted or has yet to be. Ask your human to run relevo convert in a shell, and call this again when it is done")

func (l *lateTools) tools() (mcp.Verbs, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.opened != nil {
		return l.opened.verbs, nil
	}
	needed, err := l.needed()
	if err != nil {
		return nil, err
	}
	if needed {
		return nil, errToolsNotYet
	}
	opened, err := l.open()
	if err != nil {
		return nil, err
	}
	l.opened = &opened
	return opened.verbs, nil
}

// notice is the line every result carries, "" until the tools are there.
func (l *lateTools) notice() string {
	l.mu.Lock()
	opened := l.opened
	l.mu.Unlock()
	if opened == nil {
		return ""
	}
	return opened.notice()
}

func (l *lateTools) Status(ctx context.Context, session string, a mcp.StatusArgs) (any, error) {
	verbs, err := l.tools()
	if err != nil {
		return nil, err
	}
	return verbs.Status(ctx, session, a)
}

func (l *lateTools) Send(ctx context.Context, session string, a mcp.SendArgs) (any, error) {
	verbs, err := l.tools()
	if err != nil {
		return nil, err
	}
	return verbs.Send(ctx, session, a)
}

func (l *lateTools) Done(ctx context.Context, session string, a mcp.DoneArgs) (any, error) {
	verbs, err := l.tools()
	if err != nil {
		return nil, err
	}
	return verbs.Done(ctx, session, a)
}

func (l *lateTools) Show(ctx context.Context, session string, a mcp.ShowArgs) (any, error) {
	verbs, err := l.tools()
	if err != nil {
		return nil, err
	}
	return verbs.Show(ctx, session, a)
}

func (l *lateTools) Gate(ctx context.Context, session string, a mcp.GateArgs) (any, error) {
	verbs, err := l.tools()
	if err != nil {
		return nil, err
	}
	return verbs.Gate(ctx, session, a)
}

func (l *lateTools) Wait(ctx context.Context, session string, a mcp.WaitArgs) (any, error) {
	verbs, err := l.tools()
	if err != nil {
		return nil, err
	}
	return verbs.Wait(ctx, session, a)
}
