package main

import (
	"os"
	"path/filepath"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
)

// openReadOnlyDB is the read-only opener of the peek verbs; it is a var so a test
// can make the open fail.
var openReadOnlyDB = func(path string, o db.Options) (*db.DB, error) {
	return db.OpenReadOnlySplit(path, o)
}

// loadConfigReadOnly reads config without creating, migrating or writing
// anything.
func loadConfigReadOnly(root, dir string) (config.Loaded, error) {
	path := filepath.Join(root, "relevo.db")
	if configFilesPresent(dir) || !fileExists(path) {
		return config.LoadFiles(dir)
	}
	return loadConfigFromFile(path)
}

// loadConfigFromFile opens path read-only and loads the config through it.
func loadConfigFromFile(path string) (config.Loaded, error) {
	d, err := openReadOnlyDB(path, db.Options{})
	if err != nil {
		return config.Loaded{}, err
	}
	defer func() { _ = d.Close() }()
	return config.Open(d).Load()
}

// configFilesPresent reports whether any file the import consumes, or a hooks
// directory, is present.
func configFilesPresent(dir string) bool {
	for _, name := range config.Files() {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	if info, err := os.Stat(filepath.Join(dir, "hooks")); err == nil && info.IsDir() {
		return true
	}
	return false
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
