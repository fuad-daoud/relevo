package main

import (
	"os"
	"path/filepath"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
)

// openReadOnlyDB is the read-only opener of the peek verbs; it is a var so a test
// can make the open fail.
var openReadOnlyDB = func(root, machine string) (*db.DB, error) {
	return db.Open(db.StoresDir(root), db.Options{Machine: machine, ReadOnly: true})
}

// storesExist reports whether root has stores to read. Only a finished start of
// relevo leaves both files.
func storesExist(root string) bool {
	dir := db.StoresDir(root)
	return fileExists(db.SharedPath(dir)) && fileExists(db.PrivatePath(dir))
}

// loadConfigReadOnly reads config without creating or writing anything. It
// refuses a root that has yet to be converted: its caller would otherwise start
// from an empty config, or take the daemon's lock in it.
func loadConfigReadOnly(root, dir string) (config.Loaded, error) {
	if err := db.CheckConverted(db.StoresDir(root)); err != nil {
		return config.Loaded{}, err
	}
	if configFilesPresent(dir) || !storesExist(root) {
		return config.LoadFiles(dir)
	}
	return loadConfigFromStores(root)
}

// loadConfigFromStores opens root's stores read-only and loads the config
// through them.
func loadConfigFromStores(root string) (config.Loaded, error) {
	d, err := openReadOnlyDB(root, "")
	if err != nil {
		return config.Loaded{}, err
	}
	defer func() { _ = d.Close() }()
	return config.Open(d).Load()
}

// configFilesPresent reports whether any file the import consumes is
// present.
func configFilesPresent(dir string) bool {
	for _, name := range config.Files() {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
