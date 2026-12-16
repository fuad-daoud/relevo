package main

import (
	"log/slog"
	"path/filepath"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/relevo"
)

// daemonStartupWrites brings two rows up to date on every start: the one other
// machines read to label this installation, and a client key stored under a
// stale PEM label. Neither failure stops the daemon, and the next start tries
// again. A runtime whose database a newer relevo wrote has no handle and writes
// nothing.
func daemonStartupWrites(rt *relevo.Runtime) {
	if rt.DB == nil {
		return
	}
	inst, err := installation.Load(filepath.Dir(rt.Store.DBPath()))
	if err != nil {
		slog.Warn("relevo daemon: installation file unavailable", "err", err)
	} else if err := rt.DB.Tx(func(t *db.Tx) error {
		return t.InstallationTouch(inst.ID, inst.Label, time.Now())
	}); err != nil {
		slog.Warn("relevo daemon: installation row skipped", "err", err)
	}

	// Readers accept either label, so the key stays readable throughout, and the
	// stored label is the trigger, so the rewrite needs no marker of its own.
	if wrote, err := rt.Config.NormalizeClientKey(); err != nil {
		slog.Warn("relevo daemon: client key label not updated", "err", err)
	} else if wrote {
		slog.Info("relevo daemon: client key PEM label updated")
	}
}
