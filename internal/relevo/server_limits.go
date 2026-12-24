package relevo

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// clocksAgree is how far a server's clock may be off before the end of its limits is read
// against this machine's. Below it the end stays what the provider said: the answer's own
// way here would move "until 15:00" by a moment, and every answer by another.
const clocksAgree = time.Minute

// takeServerLimits records the limits that this machine's rounds hit on a server, so that
// its own next pick and its other machines know of them. It needs no state lock. One that
// cannot be recorded is in the next answer too, so that is all a failure costs.
func takeServerLimits(rt Runtime, server string, view remote.BindingView) {
	if rt.Gates == nil || len(view.Limits) == 0 || view.LimitsAt.IsZero() {
		return
	}
	now := rt.Now().UTC()
	ahead := now.Sub(view.LimitsAt)
	var heard []availability.Heard
	for _, l := range view.Limits {
		if l.Kind != string(availability.RateLimited) || l.HitAt.IsZero() || !holdsHere(rt, l.Provider, l.Account) {
			continue
		}
		e := limitHere(l, ahead, now)
		if e.Expired(now) {
			continue
		}
		e.Note = "hit on server " + server
		heard = append(heard, availability.Heard{ID: serverLimitID(server, view.Installation, l), Entry: e})
	}
	recorded, err := rt.Gates.Hear(now, heard)
	if err != nil {
		slog.Warn("record the limits a server hit", "server", server, "err", err)
		return
	}
	if recorded > 0 {
		slog.Warn("provider rate-limited on a server", "server", server, "limits", recorded)
	}
}

// takeChainLimits is takeServerLimits for the answer about a chain, whose members each
// have their own.
func takeChainLimits(rt Runtime, server string, view remote.ChainView) {
	for _, m := range view.Members {
		takeServerLimits(rt, server, m.View)
	}
}

// holdsHere reports whether a limit of provider and login on a server is one of this
// machine's own quota. A name stands for one login on both sides, as it does in a round's
// settings. A limit without a name is of whatever login the server has: that is taken for
// this machine's only where this machine names none for the provider either. Nor does a
// server gate a provider that no candidate here uses.
func holdsHere(rt Runtime, provider, login string) bool {
	if !slices.Contains(rt.Candidates.Providers(), provider) {
		return false
	}
	serves := func(a account.Account) bool { return slices.Contains(a.Groups, provider) }
	if login == "" {
		return !slices.ContainsFunc(rt.Accounts, serves)
	}
	return slices.ContainsFunc(rt.Accounts, func(a account.Account) bool { return a.Name == login && serves(a) })
}

// limitHere is l in this machine's clock, which is ahead of the server's by ahead.
func limitHere(l remote.Limit, ahead time.Duration, now time.Time) availability.Entry {
	e := availability.Entry{
		Kind:    availability.RateLimited,
		Subject: account.GateKey(l.Provider, l.Account),
		At:      l.HitAt.Add(ahead).UTC(),
		Until:   l.Until,
		Source:  "relevo",
		Binding: l.Binding,
	}
	if e.At.After(now) {
		e.At = now
	}
	if !e.Until.IsZero() && ahead.Abs() >= clocksAgree {
		e.Until = e.Until.Add(ahead)
	}
	return e
}

// serverLimitID is the same for one limit in every answer of one server, by what the server
// itself says of it.
func serverLimitID(server, installation string, l remote.Limit) string {
	if installation != "" {
		server = installation
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		server, l.Provider, l.Account, l.Binding,
		fmt.Sprint(l.HitAt.UnixNano()), fmt.Sprint(l.Until.UnixNano()),
	}, "\x00")))
	return "server-" + hex.EncodeToString(sum[:16])
}
