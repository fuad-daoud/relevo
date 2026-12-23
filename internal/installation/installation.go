// Package installation identifies the relevo installation a state root
// belongs to. The identity is a plain file beside the database, not a row:
// a database copy, a backup or a template would otherwise clone one
// installation's id onto another machine, and a shared database would make
// every installation read the same key.
package installation

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// FileName is the installation file's name under the state root, beside
// the stores.
const FileName = "installation.json"

// fileMode is the installation file's mode. The id names this machine on
// every shared row, so the file is owner-only like the database beside it.
const fileMode = 0o600

// dirMode is the mode of the state root the file is minted into.
const dirMode = 0o700

// Installation is one installation's identity: the origin stamped on the
// shared rows this installation writes, and the label a reader shows for it.
type Installation struct {
	// ID is the installation's ULID. It is the value in every row's origin
	// column, and uniqueness comes from it alone.
	ID string `json:"id"`
	// Label is display-only, and defaults to the hostname. It is not an
	// identity: the laptop and the server may share a hostname.
	Label string `json:"label"`
	// CreatedAt is when the file was first minted.
	CreatedAt time.Time `json:"created_at"`
}

// Read returns the installation at root without minting one: ok is false when
// the file is absent, and an absent file is left absent. A read verb that must
// not write -- `relevo bugreport` opens the machine read-only -- calls this
// rather than Load, which mints the file, and a read must never mint. A file
// that is present but not this shape is still an error.
//
// Stores that took the place of others hold the file of the machine they belong to until the
// first reader puts it here, so nobody opens them as the machine that was here before.
func Read(root string) (Installation, bool, error) {
	path, came := filepath.Join(root, FileName), filepath.Join(db.StoresDir(root), FileName)
	// Looked for first: a rename can fail for the file system, as on one that is read-only,
	// before it says that there is no such file. Another reader can still be quicker.
	_, err := os.Lstat(came)
	if err == nil {
		err = os.Rename(came, path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Installation{}, false, fmt.Errorf("installation: take over the one of the stores: %w", err)
	}
	inst, err := read(path)
	if errors.Is(err, os.ErrNotExist) {
		return Installation{}, false, nil
	}
	if err != nil {
		return Installation{}, false, err
	}
	return inst, true, nil
}

// Load returns the installation at root, minting the file when it is absent.
// The file is authoritative: a second Load returns the same id, and two roots
// get different ids because each mints its own.
func Load(root string) (Installation, error) {
	inst, ok, err := Read(root)
	if err != nil {
		return Installation{}, err
	}
	if ok {
		return inst, nil
	}
	return Mint(root, hostname())
}

// read decodes the installation file at path. A missing file reports
// os.ErrNotExist so Load can mint one; a file that is not this shape is an
// error, because guessing an identity would silently restamp a machine.
func read(path string) (Installation, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Installation{}, fmt.Errorf("installation: read %s: %w", path, err)
	}
	var inst Installation
	if err := json.Unmarshal(raw, &inst); err != nil {
		return Installation{}, fmt.Errorf("installation: decode %s: %w", path, err)
	}
	if inst.ID == "" {
		return Installation{}, fmt.Errorf("installation: %s has no id: %w", path, db.ErrInvalid)
	}
	return inst, nil
}

// Mint creates the installation file in dir, with a new id. The id is written to a temp
// file and linked into place, so a racing loader sees no file or the whole
// file, never a partial one. Link rather than rename: a link fails on an
// existing file, so every loser keeps the winner's id instead of replacing it.
func Mint(dir, label string) (Installation, error) {
	path := filepath.Join(dir, FileName)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return Installation{}, fmt.Errorf("installation: create %s: %w", dir, err)
	}

	inst := Installation{ID: db.NewID(), Label: label, CreatedAt: time.Now().UTC()}
	raw, err := json.Marshal(inst)
	if err != nil {
		return Installation{}, fmt.Errorf("installation: encode %s: %w", path, err)
	}

	// os.CreateTemp opens 0600, the same mode the final file needs.
	f, err := os.CreateTemp(dir, FileName+".tmp-*")
	if err != nil {
		return Installation{}, fmt.Errorf("installation: create temp in %s: %w", dir, err)
	}
	tmp := f.Name()
	defer func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}()

	if _, err := f.Write(raw); err != nil {
		return Installation{}, fmt.Errorf("installation: write %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		return Installation{}, fmt.Errorf("installation: sync %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return Installation{}, fmt.Errorf("installation: write %s: %w", tmp, err)
	}

	if err := os.Link(tmp, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return read(path)
		}
		return Installation{}, fmt.Errorf("installation: link %s: %w", path, err)
	}
	return inst, nil
}

// hostname is the default label. A hostname that cannot be read leaves the
// label empty: the label is display-only, and the id is the identity.
func hostname() string {
	name, err := os.Hostname()
	if err != nil {
		return ""
	}
	return name
}
