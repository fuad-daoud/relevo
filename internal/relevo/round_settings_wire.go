package relevo

import (
	"github.com/fuad-daoud/relevo/internal/refusal"
)

// NoRoundSettingsError refuses a server that would run a round with its own
// candidates instead of the ones this machine sends.
func NoRoundSettingsError(server string) error {
	return refusal.New("server %s does not take a round's settings; upgrade relevo on server %s", server, server)
}
