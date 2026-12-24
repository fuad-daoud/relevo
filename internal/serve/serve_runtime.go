package serve

import (
	"fmt"
	"os"

	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/uplink"
)

// The serve-side relevo.Runtime wiring: one owner-rooted runtime per caller,
// with the server's gates and node views installed.

func (s *Server) runtime(id remote.ClientID) (relevo.Runtime, error) {
	root, err := s.ownerRoot(id)
	if err != nil {
		return relevo.Runtime{}, err
	}
	return s.runtimeAt(root), nil
}

func (s *Server) runtimeAt(root string) relevo.Runtime {
	// One copy for the whole runtime: the candidates, policy, registry and
	// accounts a pick sees all come from the same reload.
	cfg := s.live()
	st := s.ownerStore(root)
	rt := relevo.Runtime{
		Git:         cfg.Git,
		Runner:      cfg.Runner,
		Store:       st,
		Transport:   s.transport,
		Candidates:  cfg.Candidates,
		Accounts:    cfg.Accounts,
		Policy:      cfg.Policy,
		Gates:       s.gates,      // server-wide, not the owner's own
		GatesLocal:  s.gatesLocal, // plus this host's own ledger: served picks and switches honour `relevo gate` here
		InFlight:    s.inFlightFor(root),
		History:     s.cfg.DB,
		Usage:       cfg.Usage,
		Prices:      cfg.Prices,
		Now:         cfg.Now,
		StartedAt:   cfg.StartedAt,
		Roles:       cfg.Roles,
		Registry:    cfg.Registry,
		DiskFree:    cfg.DiskFree,
		Scope:       cfg.Scope,
		HeldCPUs:    func(tx *store.Tx, self string) ([]int, error) { return s.heldCPUs(root, tx, self) },
		CPUTopology: cfg.CPUTopology,
		// The reaper is server-wide: deleting an owner's abandoned session
		// runs the harness binary, which is the same for every owner.
		SessionReaper: cfg.SessionReaper,
	}
	// Each owner gets its own tmp root, so one owner's sweep can never see
	// another owner's entries. The hostile check runs on every resolution,
	// never once: /tmp is aged and writable by anyone, so a link that was fine
	// can turn planted while serve keeps running. A refusal wraps the runner so
	// the round start halts NEEDS YOU; TmpRoot stays set at the link path, since
	// an empty root would silently inherit TMPDIR.
	rt.TmpRoot = s.ownerTmpDir(root)
	target := s.ownerTmpTarget(root)
	if err := os.MkdirAll(target, ownerTmpMode); err != nil {
		rt.Runner = refuseStarts(rt.Runner, fmt.Errorf("tmp target %s: create it with mode 0700: %w", target, err))
	} else if err := ensureTmpLink(rt.TmpRoot, target, uint32(os.Geteuid())); err != nil {
		rt.Runner = refuseStarts(rt.Runner, err)
	}
	rt.CloseServedRound = CloseServedRound
	rt.KeepServed = keepBeforeRelease
	rt.ForRound, rt.WithSettings, rt.LimitSettings = s.roundRuntime, s.runtimeWith, limitSettings
	rt.FoldCheckCost = func(b store.Binding, closedRound int, r *store.Rusage) {
		foldCheckCost(rt.CostRoot, b, closedRound, r)
	}
	s.wireSeatCost(&rt, s.cfg.Root, cfg.Registry)
	// The remote send runs above the engine: the served runtime ships through
	// the same uplink functions as the CLI runtime.
	rt.RemoteSend = relevo.RemoteSendDeps{
		Send:   uplink.SendRemote,
		Ship:   uplink.Ship,
		Record: uplink.Record,
	}
	return rt
}

// wireSeatCost points one owner runtime at the serve cost history: the root
// recording writes under, and the burst seam each round's MemoryHigh comes
// from. The registry is the live snapshot the caller already holds, never a
// second live read, so the burst classifies exactly what this runtime admits.
func (s *Server) wireSeatCost(rt *relevo.Runtime, root string, reg *roles.Registry) {
	// The cost history lives under the serve root; a runtime without one
	// records nothing.
	rt.CostRoot = root
	rt.RoundBurst = roundBurstFor(root)
	rt.RoundCPUSize = roundCPUSizeFor(root)
}
