package serve

import (
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// roundAgentsDir holds the agent files of a binding's current round. The dot
// keeps it out of the round files that are sealed and served, and no binding or
// round file can have the name.
const roundAgentsDir = ".agents"

// roundAgents plans how kind runs the agents settings brought, and with write
// puts their files under the binding's directory, fresh for every start: a
// runner could have changed them since.
func roundAgents(settings remote.RoundSettings, bindingDir string, round int, kind string, role harness.RoleSpec, write bool) (*harness.RoundAgents, error) {
	docs, err := settings.AgentDocs(kind, role)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(bindingDir, roundAgentsDir, fmt.Sprintf("%03d", round))
	plan, err := harness.PlanRoundAgents(kind, dir, role.Definition, docs)
	if err != nil {
		return nil, err
	}
	for _, env := range plan.Env {
		// The round's value would take the place of the server's own config.
		if name, _, _ := strings.Cut(env, "="); os.Getenv(name) != "" {
			return nil, fmt.Errorf("this server sets %s for its own rounds, and a sent round's agents need it", name)
		}
	}
	if write {
		if err := writeRoundAgents(bindingDir, filepath.Base(dir), plan.Files); err != nil {
			return nil, err
		}
	}
	return &plan, nil
}

// writeRoundAgents replaces the agent files of a binding with files, each by a
// path below the round's directory. Everything goes through a root opened on
// the binding's directory, into directories made here: a name that climbs out
// and a link planted in the way are both refused by the system call itself.
func writeRoundAgents(bindingDir, round string, files map[string][]byte) error {
	root, err := os.OpenRoot(bindingDir)
	if err != nil {
		return fmt.Errorf("agent files: the binding's directory: %w", withoutPath(err))
	}
	defer func() { _ = root.Close() }()
	if err := root.RemoveAll(roundAgentsDir); err != nil {
		return fmt.Errorf("agent files: %w", err)
	}
	if len(files) == 0 {
		return nil
	}
	if err := root.Mkdir(roundAgentsDir, 0o700); err != nil {
		return fmt.Errorf("agent files: %w", err)
	}
	if err := root.Mkdir(roundAgentsDir+"/"+round, 0o700); err != nil {
		return fmt.Errorf("agent files: %w", err)
	}
	own, err := root.OpenRoot(roundAgentsDir + "/" + round)
	if err != nil {
		return fmt.Errorf("agent files: %w", err)
	}
	defer func() { _ = own.Close() }()
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		if err := writeNew(own, rel, files[rel]); err != nil {
			return fmt.Errorf("agent file: %w", err)
		}
	}
	return nil
}

// writeNew writes a file that must not exist yet, below root.
func writeNew(root *os.Root, rel string, body []byte) error {
	if err := root.MkdirAll(path.Dir(rel), 0o700); err != nil {
		return err
	}
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// removeRoundAgents takes a finished round's agent files away. A failure leaves
// files the next start replaces, so the caller goes on.
func removeRoundAgents(st *store.Store, name string) {
	if st == nil {
		return
	}
	_ = os.RemoveAll(filepath.Join(st.Dir(name), roundAgentsDir))
}
