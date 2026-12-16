package main

import (
	"path/filepath"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/serve"
)

// serveConfigReloader builds the reload source the running server ticks against:
// the machine database's own config store, reading the same user config dir
// loadConfig imported at startup, exactly as cmdDaemon hands rt.Config to the
// daemon's watcher. An empty configDir resolves the user config dir here, so a
// caller that already knows it passes it rather than resolving twice.
func serveConfigReloader(d *db.DB, configDir string) (*serve.ConfigRefresher, error) {
	if configDir == "" {
		var err error
		if configDir, err = userConfigRoot(); err != nil {
			return nil, err
		}
	}
	dir := filepath.Join(configDir, "relevo")
	source := config.Open(d).As("import", "imported "+dir)
	return serve.NewConfigRefresher(source, dir, time.Now), nil
}
