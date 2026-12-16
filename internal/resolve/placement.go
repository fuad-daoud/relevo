package resolve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/roles"
)

// LocalPlacement is the reserved placement entry that names this machine. It
// is also what an actor that names no placement at all gets.
const LocalPlacement = "local"

// The How words a PlacementResolution carries: explicit when a flag named the
// placement, actor when the actor's own list did.
const (
	PlacementExplicit = "explicit"
	PlacementActor    = "actor"
)

// PlacementSkip is one placement the resolver passed over, and why. The reason
// is one line: the bind line and the pick note both print it.
type PlacementSkip struct{ Name, Reason string }

// PlacementResolution is the placement a create runs under. Name is the local
// sentinel or a server name, How is "explicit" when a flag named it and
// "actor" when the actor's list did, and Skipped names every entry passed over,
// in list order. The zero value means the actor named no preference: nothing
// was probed and the local path stands.
type PlacementResolution struct {
	Name    string
	How     string
	Skipped []PlacementSkip
}

// Local reports whether this placement runs here. The zero resolution does:
// an actor that names nothing runs locally.
func (p PlacementResolution) Local() bool {
	return p.Name == "" || p.Name == LocalPlacement
}

// PlacementFlags are the invocation's flags a probe must honour. A server that
// cannot carry one of them cannot serve this binding, so the placement is
// skipped and the next entry is tried -- instead of failing loudly at the
// create, after the client has committed to a server.
type PlacementFlags struct {
	Tier    string
	Feature string
	Ticket  string
	// ChainMember asks a server whether it can carry one chain member's round
	// (a gate on a create, its result and log on the view, verify on the round
	// form); a server without remote.FeatureChainMember is a skip.
	ChainMember bool
	// ChainReader marks a chain's reader member: every server entry is a skip
	// with one fixed reason and is never probed, because a reader reads the
	// builder's artifacts on this machine.
	ChainReader bool
}

// chainReaderSkip is the one reason a chain reader's server entry is passed
// over, unprobed.
const chainReaderSkip = "a chain reader reads the builder's artifacts on this machine"

// CreatePlacement is the placement a fresh create runs under. An explicit
// --server or --local wins and is taken as given, with no probe and no
// fallback; otherwise the actor's list decides, and an absent or empty list
// keeps the local path with no probe at all.
func CreatePlacement(ctx context.Context, d Deps, role, pinned, server string, local bool, flags PlacementFlags) (PlacementResolution, error) {
	switch {
	case server != "":
		return PlacementResolution{Name: server, How: PlacementExplicit}, nil
	case local:
		return PlacementResolution{Name: LocalPlacement, How: PlacementExplicit}, nil
	}
	return choosePlacement(ctx, d, role, pinned, flags)
}

// choosePlacement reads the actor's placement list and returns the first entry
// that is viable, with every entry passed over and why. It creates nothing and
// changes nothing: every probe is a read, so a bind that lands somewhere else
// than the first choice leaves no trace on the machine it declined.
//
// An entry that is not viable is a skip. Only a failure the human must see --
// a changed certificate, or an answer this client does not understand -- is an
// error, because silently binding elsewhere after one of those would hide a
// security event behind a preference order.
func choosePlacement(ctx context.Context, d Deps, role, pinned string, flags PlacementFlags) (PlacementResolution, error) {
	info, ok := d.RoleRegistry().Role(role)
	if !ok || len(info.Placement) == 0 {
		return PlacementResolution{}, nil
	}
	gates := availability.Gates(d.Deps)

	var skipped []PlacementSkip
	for _, name := range info.Placement {
		if name == LocalPlacement {
			if _, err := ResolveRole(d.RoleRegistry(), d.Candidates, gates, pinned, role); err != nil {
				skipped = append(skipped, PlacementSkip{Name: name, Reason: err.Error()})
				continue
			}
			return PlacementResolution{Name: name, How: PlacementActor, Skipped: skipped}, nil
		}
		// A chain reader never lands on a server: its seed names paths in the
		// builder's tree, which exist only where the builder ran. The entry is
		// passed over with one fixed reason and no probe at all.
		if flags.ChainReader {
			skipped = append(skipped, PlacementSkip{Name: name, Reason: chainReaderSkip})
			continue
		}
		reason, err := probePlacement(ctx, d, name, role, pinned, flags)
		if err != nil {
			return PlacementResolution{}, err
		}
		if reason != "" {
			skipped = append(skipped, PlacementSkip{Name: name, Reason: reason})
			continue
		}
		return PlacementResolution{Name: name, How: PlacementActor, Skipped: skipped}, nil
	}
	return PlacementResolution{}, placementError(role, skipped)
}

// probePlacement asks one server whether it could run this binding. It returns
// "" when the placement is viable and a one-line reason when it is not; the
// error it also returns is reserved for the failures that must not be swallowed
// by falling through to another placement.
func probePlacement(ctx context.Context, d Deps, server, role, pinned string, flags PlacementFlags) (string, error) {
	if d.Remote == nil {
		return "no client key", nil
	}
	who, err := d.Remote.WhoAmI(ctx, server)
	if err != nil {
		return classifyProbeError(err)
	}
	if reason := unsupportedFeature(d.RoleRegistry(), role, who, flags); reason != "" {
		return reason, nil
	}
	if reason := tierAboveMax(flags.Tier, who); reason != "" {
		return reason, nil
	}
	return nothingRunsThere(d, role, pinned, who), nil
}

// nothingRunsThere is the skip reason when the server has neither the harness
// nor the login of any candidate the round would bring, "" when one could run. A
// server that reports no harness is taken to have them all.
func nothingRunsThere(d Deps, role, pinned string, who remote.WhoAmI) string {
	info, _ := d.RoleRegistry().Role(role)
	asked := false
	for _, ranked := range info.Ranked {
		c, err := d.Candidates.Resolve(ranked.Token)
		if err != nil || (pinned == "" && ranked.Off) || (pinned != "" && !names(c, pinned)) {
			continue
		}
		asked = true
		if serverRuns(d, c, who) {
			return ""
		}
	}
	if !asked || len(who.Harnesses) == 0 {
		return ""
	}
	return "it has neither the harness nor the login of any candidate"
}

func names(c candidate.Candidate, said string) bool {
	return said == c.Name || candidate.StripEffort(said) == c.Ref().String()
}

func serverRuns(d Deps, c candidate.Candidate, who remote.WhoAmI) bool {
	if !slices.Contains(who.Harnesses, c.Harness) {
		return false
	}
	mine := d.Accounts.Pool(account.Kind(c.Harness), c.Provider)
	if len(mine) == 0 {
		return true
	}
	return slices.ContainsFunc(mine, func(a account.Account) bool {
		return slices.Contains(who.Logins, remote.ServerLogin{Harness: c.Harness, Name: a.Name})
	})
}

// unsupportedFeature names the first feature this invocation needs and the
// server does not advertise, or "" when it carries them all. Every reason
// names the upgrade, because the fix is the server's, not the flag's.
func unsupportedFeature(reg *roles.Registry, role string, who remote.WhoAmI, flags PlacementFlags) string {
	if isReaderRole(reg, role) && !slices.Contains(who.Features, remote.FeatureReaders) {
		return "reader rounds unsupported; upgrade the server"
	}
	if role != "builder" && !slices.Contains(who.Features, remote.FeatureRoles) {
		return "custom actors unsupported; upgrade the server"
	}
	if flags.Feature != "" || flags.Ticket != "" {
		if !slices.Contains(who.Features, remote.FeatureLabels) {
			return "binding labels unsupported; upgrade the server"
		}
	}
	if flags.Tier != "" && !slices.Contains(who.Features, remote.FeatureTier) {
		return "permission tiers unsupported; upgrade the server"
	}
	if flags.ChainMember && !slices.Contains(who.Features, remote.FeatureChainMember) {
		return "chain members unsupported; upgrade the server"
	}
	if !slices.Contains(who.Features, remote.FeatureRoundSettings) {
		return "it does not take a round's settings; upgrade relevo on it"
	}
	return ""
}

// tierAboveMax is the skip reason for a pinned tier the server would refuse,
// or "" when no tier is pinned, the server reports no cap, or the tier is
// within it.
func tierAboveMax(tier string, who remote.WhoAmI) string {
	if tier == "" || who.MaxTier == "" {
		return ""
	}
	t, err := harness.ParseTier(tier)
	if err != nil {
		return ""
	}
	max, err := harness.ParseTier(who.MaxTier)
	if err != nil {
		return ""
	}
	if t.Above(max) {
		return fmt.Sprintf("tier %s is above the server's max tier %s", t, max)
	}
	return ""
}

// classifyProbeError maps a probe failure to its class: an unreachable server
// and a client that is not enrolled are skips, and anything else -- a changed
// certificate most of all -- is returned as it came.
func classifyProbeError(err error) (string, error) {
	var httpErr *client.HTTPError
	switch {
	case errors.As(err, &httpErr) && httpErr.Status == http.StatusUnauthorized:
		return "not enrolled", nil
	case errors.Is(err, client.ErrUnreachable):
		return "unreachable", nil
	}
	return "", err
}

func isReaderRole(reg *roles.Registry, role string) bool {
	r, ok := reg.Role(role)
	return ok && r.Shape == harness.ShapeConsult
}

// placementError is the bind failure when no placement is viable: every
// placement and its reason, so the human can see the whole list at once.
func placementError(role string, skipped []PlacementSkip) error {
	texts := make([]string, 0, len(skipped))
	for _, s := range skipped {
		texts = append(texts, fmt.Sprintf("%s (%s)", s.Name, s.Reason))
	}
	return &noViablePlacementError{text: fmt.Sprintf("no viable placement for actor %q: %s", role, strings.Join(texts, "; "))}
}

// ErrNoViablePlacement is what placementError unwraps to, so a caller
// classifies the refusal without reading its text.
var ErrNoViablePlacement = errors.New("no viable placement")

type noViablePlacementError struct{ text string }

func (e *noViablePlacementError) Error() string { return e.text }

func (e *noViablePlacementError) Unwrap() error { return ErrNoViablePlacement }
