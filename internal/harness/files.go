package harness

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"io/fs"
	"path"

	"github.com/fuad-daoud/relevo/internal/shipped"
)

// pluginFS embeds the OpenCode plugin package relevo ships beside its agent
// definitions.
//
//go:embed opencodeplugin/package.json opencodeplugin/server.ts
var pluginFS embed.FS

// ShippedFile is one file relevo installs for a harness kind beside its agent
// definitions.
type ShippedFile struct {
	Name  string // install label, e.g. "opencode-plugin/package.json"
	Path  string // home-relative install path
	Embed string // path inside the embed FS
}

// ShippedFileBytes returns the embedded bytes of one shipped file of kind. The
// path read is the table's Embed field, never the caller's name.
func ShippedFileBytes(kind, name string) ([]byte, error) {
	h, ok := Lookup(kind)
	if !ok {
		return nil, ErrNoAgentDoc
	}
	for _, f := range h.Files {
		if f.Name != name {
			continue
		}
		b, err := pluginFS.ReadFile(f.Embed)
		if err != nil {
			return nil, ErrNoAgentDoc
		}
		return b, nil
	}
	return nil, ErrNoAgentDoc
}

// RetiredFile is one file an earlier release installed for a harness kind and
// this one does not.
type RetiredFile struct {
	Name string // install label, e.g. "opencode-plugin/tui.tsx"
	Path string // home-relative install path
}

// IsRelevoCopy reports whether contents is a copy relevo itself wrote, by the
// role manifest or by the index of shipped blobs: the manifest lives in the
// machine database, so a replaced database leaves only the index to tell.
func (f RetiredFile) IsRelevoCopy(manifest map[string]string, contents []byte) bool {
	sum := sha256.Sum256(contents)
	return f.isRelevoSHA(manifest, hex.EncodeToString(sum[:]))
}

func (f RetiredFile) isRelevoSHA(manifest map[string]string, sha string) bool {
	return manifest[f.Path] == sha || shipped.Before(path.Base(f.Path), sha)
}

// removeRetired takes a kind's retired files off disk. An edited copy stays
// even under Force, which replaces an edit with a shipped copy: here there is
// none to put in its place. Only a full install looks, as with installFiles.
func removeRetired(env InstallEnv, opts InstallOptions, h Harness, manifest map[string]string) ([]InstallResult, error) {
	if opts.Role != "" {
		return nil, nil
	}
	var results []InstallResult
	for _, f := range h.Retired {
		full, err := env.HomePath(f.Path)
		if err != nil {
			return nil, err
		}
		existing, rerr := env.ReadFile(full)
		if errors.Is(rerr, fs.ErrNotExist) {
			continue
		}
		res := InstallResult{Kind: h.Kind, Role: f.Name, Path: f.Path}
		switch {
		case rerr != nil || !f.IsRelevoCopy(manifest, existing):
			res.Outcome = OutcomeKeptRetired
		case opts.DryRun:
			res.Outcome = OutcomeWouldRemove
		default:
			res.Outcome = OutcomeRemoved
			if err := env.Remove(full); err != nil {
				res.Outcome, res.Err = OutcomeError, err.Error()
			}
		}
		results = append(results, res)
	}
	return results, nil
}
