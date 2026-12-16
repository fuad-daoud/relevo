package relevo

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/view"
)

// showFiles is where one binding's round files are read. Every path it is asked for is
// spelled by the store's helpers for the binding's name, live or not.
type showFiles struct {
	// readBytes reports a file that is not there as found=false, err=nil.
	readBytes func(path string) (body []byte, found bool, err error)
	list      func() ([]string, error)
	artifacts func(round int, actor, output string) ([]view.ArtifactFile, error)
	// artifact reads one file that artifacts listed.
	artifact func(round int, actor, rel string) ([]byte, error)
}

// liveFiles are the files of the binding that has name.
func liveFiles(rt Runtime, name string) showFiles {
	return showFiles{
		readBytes: func(path string) ([]byte, bool, error) { return readBytesMissing(rt.Store.ReadFile, path) },
		list:      func() ([]string, error) { return rt.Store.RoundFiles(name) },
		artifacts: func(round int, actor, output string) ([]view.ArtifactFile, error) {
			return RoundArtifacts(rt, name, round, actor, output)
		},
		artifact: func(round int, actor, rel string) ([]byte, error) {
			return rt.Store.ReadFile(filepath.Join(rt.Store.ArtifactDir(name, round, actor), filepath.FromSlash(rel)))
		},
	}
}

// savedFiles are what was saved of the binding with this id. They are never looked for
// by the binding's name, which another one may have by now.
func savedFiles(rt Runtime, id string) showFiles {
	return showFiles{
		readBytes: func(path string) ([]byte, bool, error) {
			base := filepath.Base(path)
			body, found, err := rt.Store.ArchivedFile(id, base)
			if err != nil || found {
				return body, found, err
			}
			// A prompt's path was spelled by what the name's present binding has.
			if other, ok := otherPromptName(base); ok {
				return rt.Store.ArchivedFile(id, other)
			}
			return nil, false, nil
		},
		list: func() ([]string, error) { return rt.Store.ArchivedFiles(id) },
		artifacts: func(round int, actor, output string) ([]view.ArtifactFile, error) {
			return view.SavedArtifacts(rt.Store, id, round, actor, output)
		},
		artifact: func(round int, actor, rel string) ([]byte, error) {
			body, found, err := rt.Store.ArchivedFile(id, view.ArtifactName(round, actor, rel))
			if err == nil && !found {
				err = fmt.Errorf("artifact %q: %w", rel, ErrNoArtifact)
			}
			return body, err
		},
	}
}

// otherPromptName is the second of the two names a round's prompt has had.
func otherPromptName(base string) (string, bool) {
	if round, ok := strings.CutSuffix(base, "-prompt.md"); ok {
		return round + "-plan.md", true
	}
	round, ok := strings.CutSuffix(base, "-plan.md")
	return round + "-prompt.md", ok
}

// read is readBytes as text, in the terms of a section.
func (f showFiles) read(path string) (text string, missing bool, err error) {
	body, found, err := f.readBytes(path)
	return string(body), !found, err
}

// readArtifact returns one artifact's bytes; rel must be one that is listed.
func (f showFiles) readArtifact(round int, actor, rel string) ([]byte, error) {
	if rel == "" || remote.ContainsDotDotRel(rel) {
		return nil, fmt.Errorf("artifact %q: %w", rel, ErrNoArtifact)
	}
	files, err := f.artifacts(round, actor, "")
	if err != nil {
		return nil, err
	}
	if !listsArtifact(files, rel) {
		return nil, fmt.Errorf("artifact %q: %w", rel, ErrNoArtifact)
	}
	return f.artifact(round, actor, rel)
}

// readOutput returns the round's output bytes: the output rel, else the
// pre-rename summary.md, else nil.
func (f showFiles) readOutput(round int, actor, output string) ([]byte, error) {
	files, err := f.artifacts(round, actor, output)
	if err != nil {
		return nil, err
	}
	for _, rel := range []string{output, "summary.md"} {
		if rel != "" && listsArtifact(files, rel) {
			return f.artifact(round, actor, rel)
		}
	}
	return nil, nil
}

func listsArtifact(files []view.ArtifactFile, rel string) bool {
	for _, f := range files {
		if f.Rel == rel {
			return true
		}
	}
	return false
}

// showRound is one round of a binding as its sections need it.
type showRound struct {
	name   string
	number int
	// actor and shape locate a reader's artifact directory, and output is its resolved
	// output rel.
	actor, shape, output string
	// entries is the binding's log, for ShowLog.
	entries []store.LogEntry
	// live is the endpoint whose segments and kind render the transcript.
	live  store.Endpoint
	files showFiles
}
