package relevo

import (
	"bytes"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
)

// localSettings is rt running with s on the machine that stored it.
func localSettings(rt Runtime, s remote.RoundSettings) (Runtime, error) {
	set, err := s.CandidateSet()
	if err != nil {
		return rt, err
	}
	rt.Candidates = set
	// The order and the tier of the actor are in its registry entry.
	rt.Policy.Order, rt.Policy.Tier = nil, nil
	rt.Accounts = agentLogins(s, pinnedLogins(s, rt.Accounts))
	if rt.Roles != nil {
		rt.Roles = broughtRoles{installed: rt.Roles, settings: s}
	}
	accounts := rt.Accounts
	rt.RoundAgents = func(b store.Binding, kind string, role harness.RoleSpec, write bool) (*harness.RoundAgents, error) {
		changed, err := agentsChanged(s, loginAgentHome(accounts, b), kind, role)
		if err != nil || !changed {
			return nil, err
		}
		return PlanRoundAgents(s, rt.Store.Dir(b.Name), b.Round, kind, role, write)
	}
	rt.CannotRun = func(c candidate.Candidate) string { return localCannotRun(accounts, s, c) }
	return rt, nil
}

// pinnedLogins is the accounts s names, each in its pool alone. A pool with no
// name has none, where LoginsFor gives a sender's round all the host's: an
// account added to this machine later is a later setting.
func pinnedLogins(s remote.RoundSettings, have account.Set) account.Set {
	var out account.Set
	for _, a := range LoginsFor(s, have) {
		pool := remote.LoginPool(string(a.Harness), a.Groups[0])
		if len(s.Logins[pool]) > 0 {
			out = append(out, a)
		}
	}
	return out
}

// localCannotRun says why c cannot run with s on this machine now, "" when it
// can: a login or an agent it needs may be gone since s was stored, and running
// under another one is never the answer.
func localCannotRun(accounts account.Set, s remote.RoundSettings, c candidate.Candidate) string {
	names := s.Logins[remote.LoginPool(c.Harness, c.Provider)]
	if len(names) > 0 && len(accounts.Pool(account.Kind(c.Harness), c.Provider)) == 0 {
		return fmt.Sprintf("the %s login %s is no longer configured", c.Harness, strings.Join(names, " or "))
	}
	role, err := settingsRole(s, c.Harness)
	if err != nil {
		return err.Error()
	}
	if err := agentCannotRun(s, loginAgentHome(accounts, store.Binding{BuilderCandidate: c.Ref().String()}), c.Harness, role); err != nil {
		return "its agent is not installed as the chain has it: " + err.Error()
	}
	return ""
}

// agentLogins is have without the logins whose home cannot run the agent of s,
// where another login of the pool can: a limit must not move a round onto a login
// it cannot start on. A pool where none can keeps them all, so localCannotRun
// says why.
func agentLogins(s remote.RoundSettings, have account.Set) account.Set {
	var can account.Set
	for _, a := range have {
		home, _ := harness.AccountHome(a)
		role, err := settingsRole(s, string(a.Harness))
		if err == nil && agentCannotRun(s, home, string(a.Harness), role) == nil {
			can = append(can, a)
		}
	}
	var out account.Set
	for _, a := range have {
		_, ok := accountByName(can, a.Name)
		if ok || len(can.Pool(a.Harness, a.Groups[0])) == 0 {
			out = append(out, a)
		}
	}
	return out
}

// settingsRole is the actor of s on kind.
func settingsRole(s remote.RoundSettings, kind string) (harness.RoleSpec, error) {
	set, err := s.CandidateSet()
	if err != nil {
		return harness.RoleSpec{}, err
	}
	reg, err := s.Registry(set, harness.TierYolo)
	if err != nil {
		return harness.RoleSpec{}, err
	}
	return reg.Spec(store.Binding{Role: resolve.NormRole(s.Actor)}.WriterRole(), kind)
}

// agentCannotRun says why a round in home cannot run role with the agents of s: one
// is installed otherwise there, and a round cannot carry it.
func agentCannotRun(s remote.RoundSettings, home, kind string, role harness.RoleSpec) error {
	changed, err := agentsChanged(s, home, kind, role)
	if err == nil && changed {
		_, err = PlanRoundAgents(s, "/", 0, kind, role, false)
	}
	return err
}

// loginAgentHome is the account home b's round reads its agents from, "" for the
// harness's own.
func loginAgentHome(accounts account.Set, b store.Binding) string {
	r, err := candidate.ParseRef(b.BuilderCandidate)
	if err != nil {
		return ""
	}
	a := loginFor(Runtime{Accounts: accounts}, b, candidate.Candidate{Harness: r.Harness, Provider: r.Provider})
	if a == nil {
		return ""
	}
	home, _ := harness.AccountHome(*a)
	return home
}

// agentsChanged reports whether an agent role runs or dispatches to is
// installed otherwise than s has it. While none is, a round runs the installed
// ones: a harness takes settings from an installed agent that it refuses in one
// that comes with a round.
func agentsChanged(s remote.RoundSettings, home, kind string, role harness.RoleSpec) (bool, error) {
	own, err := ownAgentDocs(s, kind, role)
	if err != nil {
		return false, err
	}
	for name, doc := range own {
		if body, err := installedAgent(home, kind, name); err != nil || !bytes.Equal(body, doc) {
			return true, nil
		}
	}
	return false, nil
}

// ownAgentDocs is the definitions of role that s brings itself. One relevo ships
// is left out: it belongs to the relevo that runs the round.
func ownAgentDocs(s remote.RoundSettings, kind string, role harness.RoleSpec) (map[string][]byte, error) {
	docs, err := s.AgentDocs(kind, role)
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(docs, func(name string, doc []byte) bool {
		shipped, err := harness.AgentDoc(name, kind)
		return err == nil && bytes.Equal(shipped, doc)
	})
	return docs, nil
}

// installedAgent is the definition of an agent the harness would run now.
func installedAgent(home, kind, name string) ([]byte, error) {
	env := harness.OSInstallEnv()
	rel, ok := harness.AccountDefinitionPath(kind, name)
	if home != "" && ok {
		return env.ReadFile(filepath.Join(home, rel))
	}
	rel, ok = harness.DefinitionPath(kind, name)
	if !ok {
		return nil, fmt.Errorf("%s has no place for agent %s", kind, name)
	}
	path, err := env.HomePath(rel)
	if err != nil {
		return nil, err
	}
	return env.ReadFile(path)
}

// broughtRoles answers for installed definitions without those the settings
// bring: a round carries these when they are not installed.
type broughtRoles struct {
	installed harness.RoleChecker
	settings  remote.RoundSettings
}

func (r broughtRoles) Missing(kind string, definitions []string) []string {
	return r.installed.Missing(kind, r.notBrought(kind, definitions))
}

// MissingIn is Missing in one account's home; availability asks for it by this
// name.
func (r broughtRoles) MissingIn(home, kind string, definitions []string) []string {
	in, ok := r.installed.(interface {
		MissingIn(home, kind string, definitions []string) []string
	})
	if !ok {
		return r.Missing(kind, definitions)
	}
	return in.MissingIn(home, kind, r.notBrought(kind, definitions))
}

func (r broughtRoles) notBrought(kind string, definitions []string) []string {
	own, err := ownAgentDocs(r.settings, kind, harness.RoleSpec{Definitions: definitions})
	if err != nil {
		return definitions
	}
	return slices.DeleteFunc(slices.Clone(definitions), func(name string) bool { return own[name] != nil })
}
