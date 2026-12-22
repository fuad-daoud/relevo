package main

import (
	"context"
	"log/slog"

	"github.com/fuad-daoud/relevo/internal/pairing"
	"github.com/fuad-daoud/relevo/internal/store"
)

// serveMachines answers the owner's other machines while the daemon runs, when there are any
// or an invite is open. stop returns once nobody is answered any more, and can be called again.
// A request that outlasted its time can still be in a transaction then: a daemon that replaces
// itself gives that a while in HoldWrites, and what a cut leaves the same commands finish.
func serveMachines(ctx context.Context, h *daemonHandles) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	over := make(chan struct{})
	go func() {
		defer close(over)
		pairing.New(h.d, h.root, h.rt.Config).Run(ctx)
	}()
	return func() {
		cancel()
		<-over
	}
}

// machinesWait says whether another machine counts on this daemon. It finds it by the
// listener alone, and starts none. Not knowing counts as yes.
func machinesWait(root string, st *store.Store) bool {
	d, err := st.DB()
	if err == nil {
		var wait bool
		if wait, err = pairing.New(d, root, nil).Waiting(); err == nil {
			return wait
		}
	}
	slog.Warn("relevo daemon: idle read machines", "err", err)
	return true
}
