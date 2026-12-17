package relevo

import (
	"errors"
	"fmt"
	"io/fs"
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

// PlanRoundAgents plans how kind runs the agents settings brought, and with write
// puts their files under the binding's directory, fresh for every start: a
// runner could have changed them since.
func PlanRoundAgents(settings remote.RoundSettings, bindingDir string, round int, kind string, role harness.RoleSpec, write bool) (*harness.RoundAgents, error) {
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
		// The round's value would take the place of the host's own config.
		if name, _, _ := strings.Cut(env, "="); os.Getenv(name) != "" {
			return nil, fmt.Errorf("%s is set on this host for its own rounds, and the agents that came with the round need it", name)
		}
	}
	if write {
		if err := WriteRoundAgents(bindingDir, filepath.Base(dir), plan.Files); err != nil {
			return nil, err
		}
	}
	return &plan, nil
}

// WriteRoundAgents replaces the agent files of a binding with files, each by a
// path below the round's directory. Everything goes through a root opened on
// the binding's directory, into directories made here: a name that climbs out
// and a link planted in the way are both refused by the system call itself.
func WriteRoundAgents(bindingDir, round string, files map[string][]byte) error {
	root, err := os.OpenRoot(bindingDir)
	if err != nil {
		return fmt.Errorf("agent files: the binding's directory: %w", WithoutPath(err))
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
		if err := WriteNewFile(own, rel, files[rel]); err != nil {
			return fmt.Errorf("agent file: %w", err)
		}
	}
	return nil
}

// WriteNewFile writes a file that must not exist yet, below root.
func WriteNewFile(root *os.Root, rel string, body []byte) error {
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

// RemoveRoundAgents takes a finished round's agent files away. A failure leaves
// files the next start replaces, so the caller goes on.
func RemoveRoundAgents(st *store.Store, name string) {
	if st == nil {
		return
	}
	_ = os.RemoveAll(filepath.Join(st.Dir(name), roundAgentsDir))
}

// WithoutPath is err without the file it is about: the text can reach another
// machine.
func WithoutPath(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}
