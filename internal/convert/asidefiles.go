package convert

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/fuad-daoud/relevo/internal/remote"
)

// asideFiles is the folder in stores that were set aside with the files of their own
// rounds. Below it they have the paths they had below the state root.
const asideFiles = "round-files"

type movedFile struct{ from, to string }

// takeNewFiles moves the files of rounds that the old databases do not know out of the
// folders of the bindings and into stores. An older relevo gives its next round the number
// of the first of them, and takes a file of that number for one of its own: it would refuse
// to send the round, or read the other one's report.
//
// What moved is returned with an error too.
func (o Options) takeNewFiles(ctx context.Context, stores string) ([]movedFile, error) {
	old, err := openOld(ctx, o.Root)
	if err != nil {
		return nil, err
	}
	defer old.close()
	known, err := old.knownRounds(ctx)
	if err != nil {
		return nil, err
	}
	serve := o.ServeRoot
	if root, err := old.serverRoot(ctx); err != nil {
		return nil, err
	} else if root != "" && !o.serveTold {
		serve = root
	}
	news := map[owned]map[int]bool{}
	if err := eachRound(ctx, stores, old.self, func(r storedRound) {
		if known[roundOf{r.binding, r.number}] {
			return
		}
		of := owned{r.owner, r.name}
		if news[of] == nil {
			news[of] = map[int]bool{}
		}
		news[of][r.number] = true
	}); err != nil {
		return nil, err
	}
	var all []movedFile
	var errs []error
	for of, rounds := range news {
		from, below := filepath.Join(o.Root, of.name), of.name
		if of.owner != "" {
			client, ok := remote.ClientID(of.owner).Dir()
			if !ok {
				continue // no client has a folder under such a name
			}
			from, below = filepath.Join(serve, "bindings", client, of.name), filepath.Join("serve", "bindings", client, of.name)
		}
		moved, err := moveRounds(from, filepath.Join(stores, asideFiles, below), rounds)
		all, errs = append(all, moved...), append(errs, err)
	}
	return all, errors.Join(errs...)
}

// knownRounds are all rounds of the old databases, by the id their binding gets.
func (r *oldReader) knownRounds(ctx context.Context) (map[roundOf]bool, error) {
	old, err := r.bindings(ctx)
	if err != nil {
		return nil, err
	}
	all, err := matchBindings(old)
	if err != nil {
		return nil, err
	}
	known := map[roundOf]bool{}
	for _, m := range all {
		var events []oldEvent
		if m.Record != nil {
			events = append(events, m.Record.Events...)
		}
		if m.History != nil {
			events = append(events, m.History.Events...)
			for _, n := range m.History.Rounds {
				known[roundOf{m.ID, n}] = true
			}
		}
		for _, e := range events {
			known[roundOf{m.ID, e.Round}] = true
		}
	}
	return known, nil
}

// moveRounds moves everything that is named after one of rounds from a binding's folder.
func moveRounds(from, to string, rounds map[int]bool) (all []movedFile, err error) {
	for _, home := range []string{".", outFolder} {
		dir := filepath.Join(from, home)
		// A runner can make a link of its folder to any other of the owner.
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			continue
		}
		entries, err := readFolder(dir)
		if err != nil {
			return all, err
		}
		for _, e := range entries {
			m := roundName.FindStringSubmatch(e.Name())
			if m == nil {
				continue
			}
			if n, err := strconv.Atoi(m[1]); err != nil || !rounds[n] {
				continue
			}
			if err := os.MkdirAll(filepath.Join(to, home), 0o700); err != nil {
				return all, err
			}
			f := movedFile{filepath.Join(dir, e.Name()), filepath.Join(to, home, e.Name())}
			if err := os.Rename(f.from, f.to); err != nil {
				return all, fmt.Errorf("move a round's file: %w", err)
			}
			all = append(all, f)
		}
	}
	return all, nil
}

// putBack undoes takeNewFiles.
func putBack(all []movedFile) error {
	var errs []error
	for _, f := range all {
		errs = append(errs, os.Rename(f.to, f.from))
	}
	return errors.Join(errs...)
}
