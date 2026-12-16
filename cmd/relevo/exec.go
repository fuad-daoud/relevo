package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
)

// binExec is usage.Exec over the real PATH, with stderr folded into the
// error.
type binExec struct{}

func (binExec) Run(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if s := strings.TrimSpace(stderr.String()); s != "" {
			return nil, errors.New(s)
		}
		return nil, err
	}
	return out, nil
}

// binEnvExec is binExec with an environment, appended to the parent's so agy
// still finds its PATH and HOME; there is no shell, so no value is re-interpreted.
type binEnvExec struct{}

func (binEnvExec) Run(ctx context.Context, extraEnv []string, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), extraEnv...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if s := strings.TrimSpace(stderr.String()); s != "" {
			return nil, errors.New(s)
		}
		return nil, err
	}
	return out, nil
}
