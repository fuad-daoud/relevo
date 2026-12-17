package relevo

import (
	"slices"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// LoginsFor is the host's logins a round may use: in a pool the round names,
// those names in its order, and in any other pool all of them.
func LoginsFor(settings remote.RoundSettings, have account.Set) account.Set {
	var out account.Set
	seen := map[string]bool{}
	for _, c := range settings.Candidates {
		pool := remote.LoginPool(c.Harness, c.Provider)
		if seen[pool] {
			continue
		}
		seen[pool] = true
		accounts := have.Pool(account.Kind(c.Harness), c.Provider)
		names, named := settings.Logins[pool]
		if !named {
			out = appendLogins(out, accounts, c.Provider)
			continue
		}
		for _, name := range names {
			if i := slices.IndexFunc(accounts, func(a account.Account) bool { return a.Name == name }); i >= 0 {
				out = appendLogins(out, accounts[i:i+1], c.Provider)
			}
		}
	}
	return out
}

// appendLogins adds accounts for one provider only, so a login one pool names
// is not in another pool that did not.
func appendLogins(out account.Set, accounts []account.Account, provider string) account.Set {
	for _, a := range accounts {
		a.Groups = []string{provider}
		out = append(out, a)
	}
	return out
}
