package convert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
)

// SetAside takes root's stores out of use, so an older relevo that is installed again and
// the conversion after it find the old databases alone. It returns the folder they are in
// now, which nothing ever removes. The files of the rounds that only they know go with them.
//
// The caller has ended every relevo process on these stores: one that has them open goes
// on writing to them where they are.
func SetAside(ctx context.Context, o Options) (string, error) {
	o = o.withDefaults()
	release, err := o.takeTurn(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	stores := db.StoresDir(o.Root)
	for _, path := range []string{db.SharedPath(stores), filepath.Join(o.Root, oldSharedFile)} {
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return "", refuse("there is nothing to set aside: %s is not there", path)
		} else if err != nil {
			return "", err
		}
	}
	// The files go first: killed in between, the stores are still there and the same command
	// does the rest.
	moved, err := o.takeNewFiles(ctx, stores)
	if err != nil {
		// No reason to stop: stores that cannot be read are one to go back.
		o.Progress(fmt.Sprintf("files of rounds that only the stores have are still beside the older relevo's, and it may refuse to send a round of the same number until they are moved away: %v", err))
	}
	aside := filepath.Join(o.Root, asidePrefix+o.Now().UTC().Format(folderTime))
	if err = o.Step(StepTaken); err == nil {
		err = os.Rename(stores, aside)
	}
	if err != nil {
		return "", errors.Join(fmt.Errorf("set the stores aside: %w", db.NotWritable(err)), putBack(moved))
	}
	if err := flushFolder(o.Root); err != nil {
		o.Progress(fmt.Sprintf("set aside, but a power cut in the next seconds could undo it: %v", err))
	}
	return aside, nil
}

// AsideRound is a round that is in no store in use.
type AsideRound struct {
	Folder  string `json:"folder"`
	Binding string `json:"binding"`
	Number  int    `json:"number"`
	Started string `json:"started"`
}

func (r AsideRound) String() string {
	return fmt.Sprintf("%s round %d of %s, in %s", r.Binding, r.Number, r.Started, r.Folder)
}

// asideKey is one round. The id of a binding is that of its old row, so two conversions
// give it the same one, and the number is the same when the old and the new version went on
// from it apart from each other. When it began tells those two rounds from one another.
type asideKey struct {
	binding string
	number  int
	started string
}

// storedRound is a round in stores, with whose its folder is.
type storedRound struct {
	asideKey
	owner, name string
}

// roundsAside are this machine's rounds that are in stores set aside before and not in dir.
// A folder that cannot be read is in the report and no reason to stop: it stays as it is.
func roundsAside(ctx context.Context, root, dir string, rep *Report) []AsideRound {
	out := []AsideRound{}
	names, err := foldersNamed(root, asidePrefix)
	if err != nil {
		rep.note("the stores that were set aside were not looked through: %v", err)
	}
	if len(names) == 0 {
		return out
	}
	self, _, err := installation.Read(root)
	if err != nil {
		rep.note("the stores that were set aside were not looked through: %v", err)
		return out
	}
	known := map[asideKey]bool{}
	if err := eachRound(ctx, dir, self.ID, func(r storedRound) { known[r.asideKey] = true }); err != nil {
		rep.note("the stores that were set aside were not looked through: %v", err)
		return out
	}
	for _, name := range names {
		folder := filepath.Join(root, name)
		if err := eachRound(ctx, folder, self.ID, func(r storedRound) {
			if !known[r.asideKey] {
				known[r.asideKey] = true
				out = append(out, AsideRound{Folder: folder, Binding: r.name, Number: r.number, Started: r.started})
			}
		}); err != nil {
			rep.note("%s was set aside and cannot be looked through: %v", folder, err)
		}
	}
	return out
}

// eachRound hands out the rounds of machine's bindings in the stores in dir. What another
// machine ran is in its own stores, and comes from there.
func eachRound(ctx context.Context, dir, machine string, fn func(storedRound)) error {
	d, err := db.Open(dir, db.Options{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }() // it was only read
	return d.QueryReadOnly(ctx, `SELECT b.machine, b.id, b.name, r.number, r.started_at, b.owner
		FROM round r JOIN binding b ON b.id = r.binding_id ORDER BY r.started_at, b.id, r.number`, func(_ []string, v []any) error {
		number, ok := v[3].(int64)
		if !ok {
			return fmt.Errorf("round number %v: %w", v[3], db.ErrInvalid)
		}
		if text(v[0]) == machine {
			fn(storedRound{asideKey{text(v[1]), int(number), text(v[4])}, text(v[5]), text(v[2])})
		}
		return nil
	})
}

// text is a stored text, which the driver hands out as bytes where its column is a blob.
func text(v any) string {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	s, _ := v.(string)
	return s
}

// OldChange says what an older relevo did to the databases root's stores were made from,
// "" when nothing. Whoever ran it worked on old data, and nothing of that is in the stores.
//
// It reads a file only when its time differs, as that of a copy does, so it is cheap
// enough for each start of the daemon.
func OldChange(root string) (string, error) {
	if _, err := os.Stat(filepath.Join(root, oldSharedFile)); errors.Is(err, fs.ErrNotExist) {
		return "", nil // they were deleted, and there is nothing to go back to
	}
	d, err := db.Open(db.StoresDir(root), db.Options{ReadOnly: true})
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, db.ErrConvertFirst) {
		return "", nil // nothing was converted yet
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = d.Close() }() // it was only read
	raw, ok, err := d.MetaGet(convertedFromKey)
	if err != nil || !ok {
		return "", err
	}
	var from []fingerprint
	if err := json.Unmarshal([]byte(raw), &from); err != nil {
		return "", fmt.Errorf("read what the stores were made from: %w", err)
	}
	was := map[string]fingerprint{}
	for _, f := range from {
		was[f.Name] = f
	}
	for _, name := range []string{oldSharedFile, oldLocalFile} {
		// A -shm holds no data, and whoever only looks at the files makes one.
		for _, side := range []string{"", "-wal"} {
			before, had := was[name+side]
			change, err := changeOf(filepath.Join(root, name+side), before, had)
			if err != nil || change != "" {
				return change, err
			}
		}
	}
	return "", nil
}

func changeOf(path string, was fingerprint, had bool) (string, error) {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist) && had:
		return filepath.Base(path) + " is gone", nil
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("look at the old databases: %w", err)
	case !had && info.Size() == 0, had && info.Size() == was.Size && info.ModTime().Equal(was.MTime):
		return "", nil
	case had && info.Size() == was.Size:
		is, err := fingerprintOf(path)
		if err != nil || is.SHA256 == was.SHA256 {
			return "", err
		}
	}
	return filepath.Base(path) + " was written on " + info.ModTime().Local().Format(time.DateTime), nil
}
