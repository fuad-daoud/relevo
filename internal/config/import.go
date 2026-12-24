package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/usage"
)

type ImportResult struct {
	Imported []string // files consumed
	Removed  []string // paths deleted after the commit
}

type pendingSection struct {
	sec  Section
	path string
	data []byte
}

type pendingImport struct {
	sections      []pendingSection
	clientKey     keys.Keypair
	haveClientKey bool
}

// ImportFiles is the one-time migration and the way config is dropped in
// (provisioning, tests). A present file is validated, stored, and removed only
// after the commit, so a crash leaves the files and the next verb re-imports the
// same bytes idempotently. The fields that name things on this machine go to the
// local layer, as in every other write.
func (s *Store) ImportFiles(configDir string, now time.Time) (ImportResult, error) {
	// Every revision this import writes is stamped with the time the caller
	// gave, and labelled "import" unless the caller labelled it.
	s = s.WithClock(func() time.Time { return now })
	if s.source == "" {
		s.source = "import"
	}

	sections, err := readConfigSections(configDir)
	if err != nil {
		return ImportResult{}, err
	}

	clientKeyPath := filepath.Join(configDir, clientKeyFile)
	clientKey, haveClientKey, err := readClientKey(clientKeyPath)
	if err != nil {
		return ImportResult{}, err
	}

	if len(sections) == 0 && !haveClientKey {
		return ImportResult{}, nil
	}

	pending := pendingImport{
		sections:      sections,
		clientKey:     clientKey,
		haveClientKey: haveClientKey,
	}
	if err := s.commitImport(pending); errors.Is(err, db.ErrPairedBefore) {
		return ImportResult{}, fmt.Errorf("%s: %w; remove that file", clientKeyPath, err)
	} else if err != nil {
		return ImportResult{}, err
	}
	return s.afterImport(configDir, pending, clientKeyPath)
}

func readConfigSections(configDir string) ([]pendingSection, error) {
	var sections []pendingSection
	for _, sec := range Sections {
		name := FileName(sec)
		if name == "" {
			continue
		}
		path := filepath.Join(configDir, name)
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if _, err := Validate(sec, data); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if sec == Candidates {
			// An item is stored under its name, and a file may leave names out.
			if data, _, err = fillCandidateNames(data); err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
		}
		sections = append(sections, pendingSection{sec: sec, path: path, data: data})
	}
	return sections, nil
}

// commitImport stores the files read. The client key goes first and by itself,
// because it is in the other database; its file is still there until afterImport,
// so an import that stops between the two is run again whole by the next verb.
func (s *Store) commitImport(p pendingImport) error {
	var extra []Change
	if p.haveClientKey {
		if err := s.db.ClientKeyPut(s.now().UTC(), p.clientKey, nil); err != nil {
			return err
		}
		extra = append(extra, secretChange(SecretClientKey, "set"))
	}
	return s.db.Tx(func(t *db.Tx) error {
		before, err := readSnapshot(t)
		if err != nil {
			return err
		}
		for _, sf := range p.sections {
			overrides, err := readLocalPatches(t, sf.sec)
			if err != nil {
				return err
			}
			body, taken, err := splitMachineFields(sf.sec, sf.data)
			if err != nil {
				return err
			}
			if err := s.writeMachineFields(t, overrides, taken); err != nil {
				return err
			}
			if err := s.writeSection(t, sf.sec, body); err != nil {
				return err
			}
		}
		return s.record(t, before, extra)
	})
}

func (s *Store) afterImport(configDir string, p pendingImport, clientKeyPath string) (ImportResult, error) {
	var res ImportResult
	remove := func(path string) {
		err := os.Remove(path)
		if err == nil {
			res.Removed = append(res.Removed, filepath.Base(path))
			return
		}
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("config import: remove failed", "path", path, "err", err)
		}
	}

	for _, sf := range p.sections {
		res.Imported = append(res.Imported, filepath.Base(sf.path))
		remove(sf.path)
	}
	if p.haveClientKey {
		res.Imported = append(res.Imported, clientKeyFile)
		remove(clientKeyPath)
	}

	// client.pub is dead once the client key is in the database: remove it
	// when this run imported the key, or when one is already stored.
	if _, keyInDB, err := s.db.SecretGet(SecretClientKey); err != nil {
		return ImportResult{}, err
	} else if p.haveClientKey || keyInDB {
		remove(filepath.Join(configDir, clientPubFile))
	}

	// aliases.json is never read or rewritten.
	remove(filepath.Join(configDir, aliasesFile))

	// Remove the directory itself only when nothing is left in it: whatever else
	// it holds is the owner's own.
	_ = os.Remove(configDir)
	return res, nil
}

// readClientKey validates the client key file; an absent file is no data, not
// an error.
func readClientKey(path string) (key keys.Keypair, ok bool, err error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return key, false, nil
	}
	if err == nil {
		key, err = keys.ParsePrivate(raw)
	}
	if err != nil {
		return keys.Keypair{}, false, fmt.Errorf("%s: %w", path, err)
	}
	return key, true, nil
}

// LoadFiles is the read-only file load daemon --preflight and --check use:
// today's file reads, with no import and no database.
func LoadFiles(configDir string) (Loaded, error) {
	var L Loaded

	set, candWarnings, err := candidate.LoadWithWarnings(filepath.Join(configDir, FileName(Candidates)))
	if err != nil {
		return Loaded{}, err
	}
	L.Candidates = set
	L.Warnings = append(L.Warnings, candWarnings...)

	pol, polWarnings, err := policy.LoadWithWarnings(filepath.Join(configDir, FileName(Policy)))
	if err != nil {
		return Loaded{}, err
	}
	L.Policy = pol
	L.Warnings = append(L.Warnings, polWarnings...)

	rf, roleWarnings, err := roles.LoadWithWarnings(filepath.Join(configDir, FileName(Roles)))
	if err != nil {
		return Loaded{}, err
	}
	L.RolesFile = rf
	L.Warnings = append(L.Warnings, roleWarnings...)

	L.Prices, err = usage.LoadPrices(filepath.Join(configDir, FileName(Prices)))
	if err != nil {
		return Loaded{}, err
	}

	L.Servers = remote.Servers{}
	if raw, err := os.ReadFile(filepath.Join(configDir, FileName(Servers))); err == nil {
		L.Servers, err = remote.ParseServers(raw)
		if err != nil {
			return Loaded{}, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Loaded{}, fmt.Errorf("%s: %w", filepath.Join(configDir, FileName(Servers)), err)
	}

	if raw, err := os.ReadFile(filepath.Join(configDir, clientKeyFile)); err == nil {
		if _, perr := keys.ParsePrivate(raw); perr != nil {
			return Loaded{}, fmt.Errorf("%s: %w", filepath.Join(configDir, clientKeyFile), perr)
		}
		L.ClientKey = raw
	} else if !errors.Is(err, os.ErrNotExist) {
		return Loaded{}, fmt.Errorf("%s: %w", filepath.Join(configDir, clientKeyFile), err)
	}

	reg, err := roles.Build(L.RolesFile, L.Candidates, L.Policy)
	if err != nil {
		return Loaded{}, err
	}
	L.Registry = reg

	return L, nil
}
