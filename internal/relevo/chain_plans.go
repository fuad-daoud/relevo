package relevo

import (
	"os"

	"github.com/fuad-daoud/relevo/internal/store"
)

// chainCopyPlans writes the chain's own plan copies. The row stores them and
// every later send reads them, so a later edit of a source plan changes
// nothing.
func chainCopyPlans(rt Runtime, name string, bodies [][]byte) error {
	if err := os.MkdirAll(rt.Store.ChainDir(name), 0o755); err != nil {
		return err
	}
	for i, body := range bodies {
		if err := os.WriteFile(rt.Store.ChainPlanPath(name, i+1), body, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// chainRemovePlans takes back the plan copies of a start that saved no chain: the
// chain's name is free, so nothing else is in its folder. A copy that stays is named
// by no chain, so a removal that fails is ignored.
func chainRemovePlans(rt Runtime, name string, plans int) {
	for i := 1; i <= plans; i++ {
		_ = os.Remove(rt.Store.ChainPlanPath(name, i))
	}
	_ = os.Remove(rt.Store.ChainDir(name))
}

// chainStoredMembers reads back the stored members in part order, so the
// caller and its document carry what was actually written: the store fills in
// the fields it owns, like the round cap.
func chainStoredMembers(rt Runtime, members []chainMember) ([]store.Binding, error) {
	out := make([]store.Binding, 0, len(members))
	for _, m := range members {
		b, err := rt.Store.Load(m.name)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}
