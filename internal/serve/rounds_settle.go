package serve

import (
	"errors"
	"net/http"
	"strings"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
)

// settledRound is a start request whose settings were read, checked and lowered
// to this server's limits, with the runtime they make.
type settledRound struct {
	req      roundRequest
	settings remote.RoundSettings
	rt       relevo.Runtime
	settle   func(store.Binding) (store.Binding, []store.LogEntry, error)
	// notice says what this server changed, "" when it ran the round as sent.
	notice string
}

// settleRequest reads and checks the settings sent with a round and picks its
// candidate once, writing nothing. It answers the refusal itself.
func (s *Server) settleRequest(w http.ResponseWriter, rt relevo.Runtime, b store.Binding, req roundRequest) (settledRound, bool) {
	// Before the settings are stored: a running chain's member keeps to the
	// chain, and settings beside it would change what its rounds run with.
	if err := chain.RefuseRunningMemberStore(rt.Store, b.Name); err != nil {
		writeSendError(w, rt, b.Name, b, err)
		return settledRound{}, false
	}
	round, err := s.readSettings(b, req)
	if err != nil {
		code := remote.CodeInvalid
		if errors.Is(err, resolve.ErrTierAboveMax) {
			code = remote.CodeTierAboveMax
		}
		writeErr(w, http.StatusUnprocessableEntity, code, err.Error())
		return settledRound{}, false
	}
	if _, _, err := round.settle(b); err != nil {
		writeSendError(w, rt, b.Name, b, err)
		return settledRound{}, false
	}
	return round, true
}

func (s *Server) readSettings(b store.Binding, req roundRequest) (settledRound, error) {
	round := settledRound{req: req}
	owner, err := s.runtime(remote.ClientID(b.Owner))
	if err != nil {
		return round, err
	}
	limits := ServerLimits{MaxTier: owner.Policy.MaxTierOrDefault()}
	if round.settings, err = remote.ParseRoundSettings([]byte(req.Settings)); err != nil {
		return round, err
	}
	if err := validateRoundSettings(round.settings, limits); err != nil {
		return round, err
	}
	round.notice = lowerTiers(&round.settings, limits)
	lowered, note := lowerTier(req.Tier, limits)
	if round.req.Tier = lowered; note != "" {
		round.notice = note
	}
	if round.rt, err = s.runtimeWith(owner, round.settings); err != nil {
		return round, err
	}
	terms := roundTerms(round.settings)
	terms.Note = round.notice
	if terms.Candidate, err = sentCandidate(round.settings, req.Candidate); err != nil {
		return round, err
	}
	round.settle = relevo.SettleRound(round.rt, terms)
	return round, nil
}

// sentCandidate is the candidate a round names, which must be one it sent.
func sentCandidate(settings remote.RoundSettings, named string) (string, error) {
	if named == "" {
		return "", nil
	}
	for _, c := range settings.Candidates {
		if c.Name == named || c.Ref().String() == candidate.StripEffort(named) || c.Ref().String() == named {
			return c.Ref().String(), nil
		}
	}
	return "", errors.New("the round names a candidate its settings do not hold")
}

// removedCreateFields were part of a create before a round carried its own
// settings: one of them means the sender expects this server to keep to it.
var removedCreateFields = []string{"candidate", "actor", "gate", "regate", "round_timeout_ms"}

// sentByOlderClient reports whether a create still carries one of them.
func sentByOlderClient(fields []string) bool {
	for _, f := range fields {
		for _, removed := range removedCreateFields {
			if strings.EqualFold(f, removed) {
				return true
			}
		}
	}
	return false
}
