package doctor

import (
	"strings"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/jsonshape"
	"github.com/fuad-daoud/relevo/internal/policy"
)

// retiredHooksCheck is the one row for a stored hooks section and a stored
// policy.notify: both still load, so nothing else would tell their owner that no
// command runs and no webhook is posted. ok is false when neither holds anything.
//
// The section alone is information, not a warning: no verb removes it, and a
// warning nobody can clear would hide the ones they can.
func retiredHooksCheck(cfg *config.Store) (Check, bool) {
	var held []string
	if body, _, err := cfg.Body("hooks"); err == nil && jsonshape.Holds(body) {
		held = append(held, "hooks")
	}
	c := Check{Name: "hooks", Severity: SevOK}
	if body, _, err := cfg.Body(config.Policy); err == nil && policy.HoldsNotify(body) {
		held = append(held, "policy.notify")
		c.Severity = SevWarn
		c.Fix = "relevo config unset policy.notify"
	}
	if len(held) == 0 {
		return Check{}, false
	}
	c.Detail = "stored but not used: " + strings.Join(held, ", ") + "; relevo runs no hook commands and posts no webhooks"
	return c, true
}
