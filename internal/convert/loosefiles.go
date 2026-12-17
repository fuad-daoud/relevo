package convert

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/remote"
)

// outFolder is where a runner writes its files. One there stands before a file of
// the same name beside it, which v0.27.3 left where it was when both were there.
const outFolder = "out"

// roundName matches what is named after a round. A name of reservedName only ever
// stood in a row: on the disk it is a plant or a stale copy, which the old version
// did not read either.
var (
	roundName    = regexp.MustCompile(`^(\d{3})-.`)
	reservedName = regexp.MustCompile(`^\d{3}-(diff\.patch|plan-diff\.patch|chain-diff\.patch|drift\.patch|builder-segments\.json|fork-conflict\.txt|[0-9a-f]{8}-findings\.md|[0-9a-f]{8}-ask\.md)$`)
)

// looseFile is a round's file that is not in a row, by its path in its binding's
// folder.
type looseFile struct {
	name, path string
	round      int
	size       int64
	mtime      time.Time
}

// looseFiles hands out the files in the folders of this machine's bindings. They
// stay where they are: an open round is still worked on there.
func (b *builder) looseFiles(ctx context.Context, yield func(source) bool) error {
	if err := b.noteServer(ctx); err != nil {
		return err
	}
	folders, err := b.folders()
	if err != nil {
		return err
	}
	for _, dir := range slices.Sorted(maps.Keys(folders)) {
		files, skipped, err := walkLoose(dir)
		if err != nil {
			return err
		}
		for _, why := range skipped {
			b.rep.note("%s stays on the disk and is in no store", filepath.Join(dir, filepath.FromSlash(why)))
		}
		b.rep.Counts["files that are in no store and stay on the disk"] += len(skipped)
		of := folders[dir]
		if of.id == "" && len(files) > 0 {
			b.rep.Counts["files that are in no store and stay on the disk"] += len(files)
			if of.finished > 1 {
				b.rep.note("%s stays on the disk: %d files, and %d bindings only the history knows had its name", dir, len(files), of.finished)
			} else {
				b.rep.note("%s stays on the disk: %d files, and no binding here is known to have them", dir, len(files))
			}
			continue
		}
		for _, f := range files {
			b.rep.Counts["files: from the disk"]++
			if !yield(source{binding: of.id, name: f.name, round: f.round, from: fromDisk, mtime: f.mtime.UTC().Format(time.RFC3339Nano),
				open: func() (io.Reader, error) { return os.OpenInRoot(dir, filepath.FromSlash(f.path)) }}) {
				return nil
			}
		}
	}
	return nil
}

// noteServer says when the server of this machine last ran with folders somewhere
// else. They are not read without a word from a person: the databases may be a copy
// that was taken to another place, and the folders those of a server at work.
func (b *builder) noteServer(ctx context.Context) error {
	value, ok, err := b.old.kvValue(ctx, serverPointer)
	if err != nil || !ok {
		return err
	}
	var at struct {
		Root string `json:"root"`
	}
	if json.Unmarshal(value, &at) == nil && at.Root != "" && filepath.Clean(at.Root) != filepath.Clean(b.serve) {
		b.rep.note("the server of this machine last kept its folders in %s, which was not read: --state names another one", at.Root)
	}
	return nil
}

// serverPointer is the kv row in which a server says where it runs.
const serverPointer = "serve.daemon"

// holder is the binding a folder is of. finished is how many that only the history knows
// had the folder's name.
type holder struct {
	id       string
	finished int
	// since orders those with a record: the live one has the folder, and the one made last
	// when none is live.
	since string
}

// take gives a folder to a binding only the history knows while it is the only one of its
// name. The history never says which client a binding was of, so it has no folder of one.
func (h *holder) take(id string) {
	h.finished++
	switch {
	case h.since != "":
	case h.finished == 1:
		h.id = id
	default:
		h.id = ""
	}
}

// owned is what the name of a folder is made of.
type owned struct{ owner, name string }

// holders are the bindings of this machine by the folder they would have.
func (b *builder) holders() (map[owned]holder, error) {
	out := map[owned]holder{}
	for _, m := range b.all {
		if m.Record == nil || m.Record.Machine != b.old.self {
			continue
		}
		c := cellReader{row: m.Record.Row}
		k := owned{m.Record.Owner, m.Record.Name}
		created, err := timeOf(cmp.Or(m.Record.CreatedAt, noTime))
		if err != nil {
			return nil, fmt.Errorf("binding %s: when it was made: %w", m.ID, err)
		}
		since := "0" + created + " " + m.ID
		if c.optional("archived_at") == "" && !b.offList[m.ID] {
			since = "1"
		}
		if c.err != nil {
			return nil, c.err
		}
		if since > out[k].since {
			out[k] = holder{id: m.ID, since: since}
		}
	}
	for _, m := range b.all {
		if m.Record == nil && m.History.Machine == b.old.self {
			k := owned{name: m.History.Name}
			h := out[k]
			h.take(m.ID)
			out[k] = h
		}
	}
	return out, nil
}

// folders are the folders a binding may have, with whose each is. One that is nobody's has
// no binding, and the report names it when a round's files are in it.
func (b *builder) folders() (map[string]holder, error) {
	whose, err := b.holders()
	if err != nil {
		return nil, err
	}
	out := map[string]holder{}
	add := func(root, owner string) error {
		entries, err := readFolder(root)
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				out[filepath.Join(root, e.Name())] = whose[owned{owner, e.Name()}]
			}
		}
		return err
	}
	if err := add(b.old.root, ""); err != nil {
		return nil, err
	}
	delete(out, b.serve)
	held := filepath.Join(b.serve, "bindings")
	clients, err := readFolder(held)
	if err != nil {
		return nil, err
	}
	for _, e := range clients {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(held, e.Name())
		if client, ok := remote.IDFromDir(e.Name()); ok {
			err = add(dir, string(client))
		} else {
			err = addStray(out, dir)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// addStray adds a folder that is in the place of a client's and names none, and those in
// it, as nobody's: a binding can have the name of any of them and is not theirs.
func addStray(out map[string]holder, dir string) error {
	out[dir] = holder{}
	entries, err := readFolder(dir)
	for _, e := range entries {
		// What a round or its runner made here is found with dir itself.
		if e.IsDir() && e.Name() != outFolder && !roundName.MatchString(e.Name()) {
			out[filepath.Join(dir, e.Name())] = holder{}
		}
	}
	return err
}

func readFolder(dir string) ([]fs.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}

// walkLoose lists the files of rounds in a binding's folder, by name, and what is
// named like one and is not read. Of two with one name the one that stands is first.
// Links are not followed: a runner can make one to any file of the owner.
func walkLoose(dir string) (files []looseFile, skipped []string, err error) {
	for _, home := range []string{outFolder, "."} {
		if info, err := os.Lstat(filepath.Join(dir, home)); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, nil, err
		} else if !info.IsDir() {
			skipped = append(skipped, home)
			continue
		}
		entries, err := os.ReadDir(filepath.Join(dir, home))
		if err != nil {
			return nil, nil, err
		}
		for _, e := range entries {
			round := 0
			if m := roundName.FindStringSubmatch(e.Name()); m != nil {
				_, _ = fmt.Sscanf(m[1], "%d", &round) // it is three digits
			}
			if round == 0 {
				continue
			}
			if reservedName.MatchString(e.Name()) {
				skipped = append(skipped, filepath.ToSlash(filepath.Join(home, e.Name())))
				continue
			}
			more, not, err := below(dir, home, e.Name(), round)
			if err != nil {
				return nil, nil, err
			}
			files, skipped = append(files, more...), append(skipped, not...)
		}
	}
	slices.SortStableFunc(files, func(a, b looseFile) int { return strings.Compare(a.name, b.name) })
	return files, skipped, nil
}

// below lists the file top in home, or every file under it.
func below(dir, home, top string, round int) (files []looseFile, skipped []string, err error) {
	base := filepath.Join(dir, home)
	err = filepath.WalkDir(filepath.Join(base, top), func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if strings.HasPrefix(e.Name(), ".") || !e.IsDir() && !e.Type().IsRegular() {
			skipped = append(skipped, filepath.ToSlash(filepath.Join(home, rel)))
			if e.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if e.IsDir() {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		files = append(files, looseFile{name: name, path: filepath.ToSlash(filepath.Join(home, rel)), round: round, size: info.Size(), mtime: info.ModTime()})
		return nil
	})
	return files, skipped, err
}
