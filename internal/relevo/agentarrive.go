package relevo

import (
	"errors"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/harness"
)

// RenderArrivedAgents writes the harness files of the agents that other machines sent since
// it last ran, under the same rules as this machine's own: a definition lands where the
// applier puts that kind and agent, a source is rendered for the harnesses that are here,
// and nothing an entry says is a path.
//
// kept names the files that stay because a person wrote or edited them here. An agent that
// could not be written stays on the list for the next call, so this is run after every
// exchange and at a start.
func RenderArrivedAgents(cfg *config.Store, env harness.InstallEnv) (kept []string, err error) {
	// A runtime's store writes no files, and one that does not here would leave every agent
	// as it was without a word.
	cfg = cfg.WithFiles(AgentFileApplier())
	var edited []string
	kept, err = cfg.RenderArrived(func(agent string) error {
		results, err := InstallCustomAgents(cfg, env, harness.InstallOptions{Role: agent})
		if err != nil {
			return err
		}
		var failed error
		for _, r := range results {
			switch {
			case r.Path == "":
				// A shipped agent has the name, and that does not change by trying again.
			case r.Outcome == harness.OutcomeError:
				failed = errors.Join(failed, fmt.Errorf("agent %s for %s: %s", agent, r.Kind, r.Err))
			case r.Outcome == harness.OutcomeKeptDiffers:
				edited = append(edited, r.Path)
			}
		}
		return failed
	})
	return append(kept, edited...), err
}
