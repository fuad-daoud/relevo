package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/machinesync"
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
		p := pairing.New(h.d, h.root, h.rt.Config)
		p.Exchange = exchangeOf(h.d, h.rt.Config)
		p.Run(ctx)
	}()
	return func() {
		cancel()
		<-over
	}
}

// exchangeOf is what this machine exchanges with the owner's other ones. It sees the shared
// database alone, apart from what it keeps of the peers.
func exchangeOf(d *db.DB, cfg *config.Store) *machinesync.Exchange {
	shared := d.SharedOnly()
	deps := machinesync.Deps{DB: shared, Peers: d, Config: config.Open(shared), Now: time.Now}
	return machinesync.New(deps, func() {
		env, err := agentInstallEnv()
		if err != nil {
			slog.Warn("agents of another machine not written", "err", err)
			return
		}
		renderArrived(cfg, env)
	})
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
