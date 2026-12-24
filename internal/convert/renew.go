package convert

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/pairing"
	"github.com/fuad-daoud/relevo/internal/store"
)

const (
	// renewedPrefix starts the name of the folder with what a machine had before it became a
	// new one. It holds the new stores until the two change places.
	renewedPrefix = ".stores.renewed-"
	// renewedKey is the row in the new stores with what a renewal did, until a person was
	// told.
	renewedKey = "machine.renewed"
	// clientsKey is the row with the clients of this machine's server, which serve writes.
	clientsKey = "serve.clients"
)

// The steps Options.Step is told of by Renew, besides StepHeld.
const (
	StepMade    = "made"
	StepNamed   = "named"
	StepMoved   = "moved"
	StepSwapped = "exchanged"
)

// Renewal is what Renew asks of its caller.
type Renewal struct {
	// Ready refuses while something here still needs the old stores. It is asked before
	// anything is stopped, and again when nothing can begin any more.
	Ready func(context.Context) error
	// DaemonPID is the daemon that runs on the stores, 0 when none does, and DaemonStarted
	// when it wrote that.
	DaemonPID     int
	DaemonStarted time.Time
	// Servers are the names of the servers in the settings.
	Servers []string
}

// Renewed is what a renewal did.
type Renewed struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Key   string `json:"key"`
	OldID string `json:"old_id"`
	// OldKey is the public key the machine was known by, empty when nothing here says.
	OldKey   string `json:"old_key"`
	Folder   string `json:"folder"`
	Bindings int    `json:"bindings"`
	Rounds   int    `json:"rounds"`
	// Uncollected are the rounds of this machine's clients that nobody else is known to
	// have.
	Uncollected int      `json:"uncollected"`
	Servers     []string `json:"servers"`
}

// Renew makes the machine at o.Root a new one, with a new id and key, and sets aside whole
// what it had. The new one keeps the settings and the secrets that are only this computer's.
//
// Whenever it ends, by an error, a kill or a power cut, the root has the old stores or the
// new ones: the new ones are made whole under another name, and one step exchanges the two.
// What a killed run left is removed by the next, or is what Unreported tells of.
func Renew(ctx context.Context, o Options, r Renewal) (done *Renewed, err error) {
	o.own = []string{store.DaemonLockFile(o.Root), store.InUseLock(o.Root)}
	o = o.withDefaults()
	if err := r.Ready(ctx); err != nil {
		return nil, err
	}
	release, err := o.takeTurn(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	var daemon []process
	if r.DaemonPID != 0 {
		daemon = []process{{pid: r.DaemonPID, started: r.DaemonStarted}}
	}
	if err := o.unused(ctx, r.DaemonPID); err != nil {
		return nil, err
	}
	letGo, err := o.holdOld(ctx, daemon)
	if len(daemon) > 0 && !slices.Contains(o.holders(), r.DaemonPID) {
		o.Progress("the daemon was stopped: if a service ran it, start that service again; otherwise the next command that needs a daemon starts one")
	}
	if err != nil {
		return nil, err
	}
	defer letGo()
	if err := o.Step(StepHeld); err != nil {
		return nil, err
	}
	if err := r.Ready(ctx); err != nil {
		return nil, err
	}
	return o.renew(ctx, r)
}

// unused refuses, before anything is stopped, while a process besides the daemon has the
// stores open. A short command is given time to end.
func (o Options) unused(ctx context.Context, daemon int) error {
	for end := time.Now().Add(o.graceLimit); ; {
		others := slices.DeleteFunc(o.holders(), func(pid int) bool { return pid == daemon })
		if len(others) == 0 {
			return nil
		}
		if time.Now().After(end) {
			return refuse("something still has the data open: %s, and then run this again", o.endTheRest(ctx))
		}
		select {
		case <-time.After(stopPoll):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (o Options) renew(ctx context.Context, r Renewal) (_ *Renewed, err error) {
	if err := o.sweepRenewed(); err != nil {
		return nil, err
	}
	defer func() {
		// The name of new stores that are not in use would tell a person that they are the
		// old data.
		if err != nil {
			err = errors.Join(err, o.sweepRenewed())
		}
	}()
	was, err := installation.Load(o.Root)
	if err != nil {
		return nil, err
	}
	stores := db.StoresDir(o.Root)
	done := &Renewed{Name: was.Label, OldID: was.ID, Servers: append([]string{}, r.Servers...)}
	stamp := o.Now().UTC().Format(folderTime)
	done.Folder = filepath.Join(o.Root, renewedPrefix+stamp)
	loose, err := o.makeNew(ctx, stores, stamp, done)
	if err != nil {
		return nil, err
	}
	// First its identity, as the exchange puts another in its place.
	kept := filepath.Join(stores, asideFiles)
	if err := errors.Join(os.MkdirAll(kept, 0o700), os.Link(filepath.Join(o.Root, installation.FileName), free(filepath.Join(kept, installation.FileName)))); err != nil {
		return nil, fmt.Errorf("keep the old identity: %w", err)
	}
	moved, err := moveAll(loose)
	if err == nil {
		err = o.Step(StepMoved)
	}
	if err == nil {
		if err = exchange(done.Folder, stores); err != nil {
			err = fmt.Errorf("exchange the stores in one step, which the file system has to be able to: %w", err)
		}
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("nothing was changed: %w", err), putBack(moved))
	}
	// They have changed places, so nothing from here on makes it undone. The new identity
	// came with the stores, and the next to ask for it puts it in its place.
	if err := o.Step(StepSwapped); err != nil {
		return nil, err
	}
	if err := flushFolder(o.Root); err != nil {
		o.Progress(fmt.Sprintf("renewed, but a power cut in the next seconds could undo it: %v", err))
	}
	return done, nil
}

// exchange is a variable so a test can answer as a file system does that cannot.
var exchange = swap

// sweepRenewed removes the new stores that a run made and never took into use. They are the
// ones with an identity: it leaves the stores as soon as they are used.
func (o Options) sweepRenewed() error {
	names, err := foldersNamed(o.Root, renewedPrefix)
	if err != nil {
		return err
	}
	for _, name := range names {
		if _, err := os.Lstat(filepath.Join(o.Root, name, installation.FileName)); err != nil {
			continue
		}
		if err := os.RemoveAll(filepath.Join(o.Root, name)); err != nil {
			return fmt.Errorf("remove what an interrupted renewal made: %w", err)
		}
	}
	return sweepBuilding(o.Root)
}

// makeNew makes the stores of the new machine under done.Folder, and returns what lies
// loose beside the old ones and belongs to them.
func (o Options) makeNew(ctx context.Context, stores, stamp string, done *Renewed) (loose []movedFile, err error) {
	from, err := db.Open(stores, db.Options{Machine: done.OldID, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = from.Close() }() // it was only read
	if loose, err = o.looseFolders(ctx, from, stamp, done); err != nil {
		return nil, err
	}
	if done.OldKey, err = knownBy(from, done.OldID); err != nil {
		return nil, err
	}
	// A half made one keeps a name that every run sweeps.
	dir := filepath.Join(o.Root, buildingPrefix+rand.Text())
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, db.NotWritable(err)
	}
	inst, err := installation.Mint(dir, done.Name)
	if err != nil {
		return nil, err
	}
	done.ID = inst.ID
	if err := o.fill(dir, from, done); err != nil {
		return nil, fmt.Errorf("make the new stores: %w", err)
	}
	for _, path := range []string{db.SharedPath(dir), db.PrivatePath(dir)} {
		if err := settle(ctx, path); err != nil {
			return nil, fmt.Errorf("make the new stores: %w", err)
		}
	}
	if err := errors.Join(flushFolder(dir), o.Step(StepMade)); err != nil {
		return nil, err
	}
	if err := os.Rename(dir, done.Folder); err != nil {
		return nil, fmt.Errorf("make the new stores: %w", err)
	}
	return loose, o.Step(StepNamed)
}

// fill gives the new stores what is only this computer's. Opening them makes the key.
func (o Options) fill(dir string, from *db.DB, done *Renewed) (err error) {
	to, err := db.Open(dir, db.Options{Machine: done.ID, Label: done.Name})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, to.Close()) }()
	if done.Key, err = storedKey(to); err != nil {
		return err
	}
	secrets, err := from.SecretNames()
	if err != nil {
		return err
	}
	local, err := from.SettingLocalKeys("")
	if err != nil {
		return err
	}
	clients, serves, err := from.KVGet(clientsKey)
	if err != nil {
		return err
	}
	told, _ := json.Marshal(done) // texts and numbers always encode
	now := o.Now()
	if err := to.Tx(func(t *db.Tx) error {
		for _, key := range local {
			patch, _, err := from.SettingLocalGet(key)
			if err := errors.Join(err, t.SettingLocalPut(key, patch, now)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return to.Private().Tx(func(t *db.Tx) error {
		for _, name := range secrets {
			if slices.Contains(pairing.OwnSecrets, name) {
				continue
			}
			value, _, err := from.SecretGet(name)
			if err := errors.Join(err, t.SecretPut(name, value, now)); err != nil {
				return err
			}
		}
		if serves {
			if err := t.KVPut(clientsKey, clients); err != nil {
				return err
			}
		}
		return t.KVPut(renewedKey, told)
	})
}

// storedKey is the public line of the key in d, empty when it has none that can be read.
func storedKey(d *db.DB) (string, error) {
	raw, _, err := d.SecretGet(db.ClientKey)
	if err != nil {
		return "", err
	}
	key, err := keys.ParsePrivate(raw)
	if err != nil {
		return "", nil
	}
	return keys.MarshalPublic(key.Public, ""), nil
}

// knownBy is the public key that others know machine by: the one of its list, which it may
// have lost since, or else the stored one.
func knownBy(d *db.DB, machine string) (string, error) {
	heads, err := d.ListHeads()
	if err != nil {
		return "", err
	}
	for _, h := range heads {
		if h.Machine == machine {
			return h.PublicKey, nil
		}
	}
	return storedKey(d)
}

// looseFolders are the folders of the bindings and the chains, and those of a server: a
// new binding of the same name would write into them, and a server removes the
// repositories of bindings it does not know. It counts what the machine had besides.
//
// The worktrees stay, because git finds them by their path.
func (o Options) looseFolders(ctx context.Context, d *db.DB, stamp string, done *Renewed) (all []movedFile, err error) {
	kept := filepath.Join(db.StoresDir(o.Root), asideFiles)
	below := func(name string) {
		all = append(all, movedFile{filepath.Join(o.Root, name), filepath.Join(kept, name)})
	}
	below(".chains")
	below("serve")
	if err := d.QueryReadOnly(ctx, `SELECT machine, name, removed_at IS NULL FROM binding WHERE owner = ''`, func(_ []string, v []any) error {
		if text(v[0]) != done.OldID {
			return nil
		}
		done.Bindings++
		if name := text(v[1]); v[2] == int64(1) && store.ValidName(name) == nil {
			below(name)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for stmt, into := range map[string]*int{
		`SELECT machine, COUNT(*) FROM round WHERE owner = '' GROUP BY machine`: &done.Rounds,
		`SELECT b.machine, COUNT(*) FROM served_round s JOIN binding b ON b.id = s.binding_id
			WHERE b.owner <> '' AND s.confirmed_at IS NULL GROUP BY b.machine`: &done.Uncollected,
	} {
		if err := d.QueryReadOnly(ctx, stmt, func(_ []string, v []any) error {
			if n, ok := v[1].(int64); ok && text(v[0]) == done.OldID {
				*into = int(n)
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	// A server can have a state directory of its own, which only the paths of its
	// repositories tell: <directory>/repos/<client>/<repository>.
	err = d.QueryReadOnly(ctx, `SELECT DISTINCT json_extract(local_doc, '$.serve.bare_repo') FROM binding WHERE owner <> ''`, func(_ []string, v []any) error {
		at := filepath.Dir(filepath.Dir(filepath.Dir(text(v[0]))))
		f := movedFile{at, at + ".renewed-" + stamp}
		if text(v[0]) != "" && at != filepath.Join(o.Root, "serve") && !slices.Contains(all, f) {
			all = append(all, f)
		}
		return nil
	})
	return all, err
}

// moveAll moves what is there. What moved is returned with an error too.
func moveAll(all []movedFile) (moved []movedFile, err error) {
	for _, f := range all {
		f.to = free(f.to)
		if err := os.Rename(f.from, f.to); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return moved, fmt.Errorf("set %s aside: %w", f.from, err)
		}
		moved = append(moved, f)
	}
	return moved, nil
}

// free is path, or path with a number behind it where a killed run put something already.
func free(path string) string {
	for n, next := 2, path; ; n++ {
		if _, err := os.Lstat(next); err != nil {
			return next
		}
		next = fmt.Sprintf("%s-%d", path, n)
	}
}

// Unreported is what a renewal did whose command ended before it said so, nil when there is
// none.
func Unreported(root string) (*Renewed, error) {
	d, err := db.Open(db.StoresDir(root), db.Options{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Close() }() // it was only read
	raw, ok, err := d.KVGet(renewedKey)
	if err != nil || !ok {
		return nil, err
	}
	var done Renewed
	if err := json.Unmarshal(raw, &done); err != nil {
		return nil, fmt.Errorf("read what the renewal did: %w", err)
	}
	return &done, nil
}

// Reported notes that a person was told what the renewal did.
func Reported(root string) error {
	d, err := store.OpenStores(root, 0)
	if err != nil {
		return err
	}
	return errors.Join(d.KVDelete(renewedKey), d.Close())
}
