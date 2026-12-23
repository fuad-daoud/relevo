package upgrade

import (
	"context"
	"errors"
	"os/exec"
	"strings"

	"github.com/fuad-daoud/relevo/internal/text"
)

// StoresCapability is the token `daemon --preflight` prints on its ok line. That
// command opens nothing, so the static token is what says that the candidate
// keeps its data in the stores folder.
const StoresCapability = "stores=1"

// SplitCapability is the token beside it that a daemon of v0.27.3 looks for before it
// becomes a candidate. Without it that daemon would stay, on data nothing converts until
// somebody types a command.
const SplitCapability = "split=1"

// CheckStoresCapability refuses a re-exec candidate whose --preflight output lacks
// the token. An older relevo reads and writes the databases the stores were made
// from: a daemon that became one would go on from the day of the conversion, on
// files this relevo never looks at again.
func CheckStoresCapability(preflightOut string) error {
	for _, field := range strings.Fields(preflightOut) {
		if field == StoresCapability {
			return nil
		}
	}
	return errors.New("candidate is older than the stores (no " + StoresCapability + " in its --preflight); refusing re-exec")
}

// Preflight is the candidate check the daemon's watcher runs: the candidate's own
// --preflight decides its fitness, and the token in its output whether this daemon
// may become it.
func Preflight(ctx context.Context, path string) error {
	out, err := exec.CommandContext(ctx, path, "daemon", "--preflight").CombinedOutput()
	if err != nil {
		if line := text.FirstLine(string(out)); line != "" {
			return errors.New(line)
		}
		return err
	}
	return CheckStoresCapability(string(out))
}
