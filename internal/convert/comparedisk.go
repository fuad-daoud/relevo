package convert

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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

// rowOnly are the names no file on the disk has, unless something put it there.
var rowOnly = []string{"diff.patch", "plan-diff.patch", "chain-diff.patch", "drift.patch", "builder-segments.json", "fork-conflict.txt"}

var ofConsult = regexp.MustCompile(`^[0-9a-f]{8}-(findings|ask)\.md$`)

// diskFiles hashes the files in the folders of this machine's bindings.
func (c *comparer) diskFiles(_ context.Context, jobs *crew, found func(oldFileBody)) error {
	owners := map[string]string{c.old.root: ""}
	clients, err := os.ReadDir(filepath.Join(c.serve, "bindings"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, e := range clients {
		if id, ok := remote.IDFromDir(e.Name()); ok && e.IsDir() {
			owners[filepath.Join(c.serve, "bindings", e.Name())] = string(id)
		}
	}
	for _, root := range slices.Sorted(maps.Keys(owners)) {
		folders, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		for _, e := range folders {
			path := filepath.Join(root, e.Name())
			if !e.IsDir() || e.Name()[0] == '.' || path == c.serve {
				continue
			}
			id := c.folderOf(owners[root], e.Name())
			if id == "" {
				continue // the report says which folders no binding has
			}
			if err := c.diskFolder(path, id, jobs, found); err != nil {
				return err
			}
		}
	}
	return nil
}

// folderOf is the binding whose folder has a name: the live one, else the one made last,
// and where the old list had none of the name, the history's if that had exactly one.
func (c *comparer) folderOf(owner, name string) string {
	id, at := "", ""
	var finished []string
	for _, got := range c.bindings {
		if got.text("machine") != c.old.self || got.text("owner") != owner || got.text("name") != name {
			continue
		}
		if c.finished[got.text("id")] {
			finished = append(finished, got.text("id"))
			continue
		}
		when := "a" + got.text("created_at") + " " + got.text("id")
		if got["removed_at"] == nil {
			when = "b"
		}
		if when > at {
			id, at = got.text("id"), when
		}
	}
	if id == "" && len(finished) == 1 {
		return finished[0]
	}
	return id
}

func (c *comparer) diskFolder(dir, id string, jobs *crew, found func(oldFileBody)) error {
	names := map[string]string{} // by the path: a file beside out/ can have the name of one in it
	for _, home := range []string{dir, filepath.Join(dir, "out")} {
		if info, err := os.Lstat(home); err != nil || !info.IsDir() {
			continue
		}
		if err := filesOfRounds(home, names); err != nil {
			return err
		}
	}
	for path, name := range names {
		b := oldFileBody{from: path, binding: id, round: numberOf(name), names: []string{name}}
		if err := jobs.run(0, func() error {
			if err := b.read(path); err != nil {
				return err
			}
			found(b)
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// filesOfRounds adds the files under home that are a round's, with their names.
func filesOfRounds(home string, names map[string]string) error {
	return filepath.WalkDir(home, func(path string, e fs.DirEntry, err error) error {
		if err != nil || path == home {
			return err
		}
		rel, err := filepath.Rel(home, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		top, _, _ := strings.Cut(rel, "/")
		// The old version read no reserved name on the disk, nor what is below one.
		if numberOf(top) == 0 || e.Name()[0] == '.' || slices.Contains(rowOnly, top[4:]) || ofConsult.MatchString(top[4:]) {
			if e.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if e.Type().IsRegular() {
			names[path] = rel
		}
		return nil
	})
}

func (b *oldFileBody) read(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // it was only read
	info, err := f.Stat()
	if err != nil {
		return err
	}
	b.mtime = info.ModTime().UTC().Format(time.RFC3339Nano)
	sum := sha256.New()
	b.size, err = io.Copy(sum, f)
	b.hash = hex.EncodeToString(sum.Sum(nil))
	return err
}

// numberOf is the round a name begins with, 0 for none.
func numberOf(name string) int {
	if len(name) < 5 || name[3] != '-' {
		return 0
	}
	n := 0
	for _, digit := range []byte(name[:3]) {
		if digit < '0' || digit > '9' {
			return 0
		}
		n = n*10 + int(digit-'0')
	}
	return n
}
