package db

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenReadOnlyMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent.db")
	_, err := Open(path, Options{ReadOnly: true})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open missing file err = %v, want wrapping os.ErrNotExist", err)
	}
}

func TestOpenChmodsBothFiles(t *testing.T) {
	dir := t.TempDir()
	for _, path := range bothFiles(dir) {
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatalf("write placeholder: %v", err)
		}
	}
	directOpen(t, dir, Options{})
	for _, path := range bothFiles(dir) {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %#o, want 0600", filepath.Base(path), info.Mode().Perm())
		}
	}
}
