package serve

import (
	"log/slog"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// tellLimits puts in view the limits that owner's rounds hit here and that still hold. An
// entry without an owner was hit by nobody's round, such as one a client forwarded, and is
// told to nobody. The reason stays here: it is a line of a harness on this server.
func (s *Server) tellLimits(view *remote.BindingView, owner string) {
	if owner == "" {
		return
	}
	l, err := availability.LoadLedger(s.gates)
	if err != nil {
		slog.Warn("read the limits to tell a client of", "err", err)
		return
	}
	now := s.cfg.Now()
	for _, e := range l.Prune(now).Entries {
		provider, login, ok := account.ParseGateKey(e.Subject)
		if e.Kind != availability.RateLimited || e.Owner != owner || e.Unsent || !ok {
			continue
		}
		view.Limits = append(view.Limits, remote.Limit{
			Provider: provider, Account: login, Kind: string(e.Kind), Binding: e.Binding, HitAt: e.At, Until: e.Until,
		})
	}
	if len(view.Limits) > 0 {
		view.LimitsAt = now
	}
}
