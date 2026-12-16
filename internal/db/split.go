package db

import (
	"errors"
	"path/filepath"
	"strings"
)

// The two-file split: every table and every kv namespace has exactly one home,
// the shared database or the machine-local file beside it, and the code that
// owns a row binds the file through LocalOrSelf. Both files run the same
// migrations, so placement is a routing decision and never a schema fork.

// splitKVKey is the local kv key a finished split is recorded under.
const splitKVKey = "split-local.v1"

// SplitPath is the machine-local file beside a shared database: the shared name
// with `-local` before its extension, in the same directory. A path without an
// extension gains the suffix whole, so two opens can never collide on it.
func SplitPath(shared string) string {
	ext := filepath.Ext(shared)
	if ext == "" {
		return shared + "-local"
	}
	return strings.TrimSuffix(shared, ext) + "-local" + ext
}

// OpenSplit opens the shared database at path and the machine-local file beside
// it, applying the same migrations to both. The split is a placement decision,
// so the schema is never forked and existing call sites keep working.
func OpenSplit(path string, o Options) (*DB, error) {
	shared, err := open(path, o)
	if err != nil {
		return nil, err
	}
	local, err := open(SplitPath(path), o)
	if err != nil {
		if cerr := shared.Close(); cerr != nil {
			return nil, errors.Join(err, cerr)
		}
		return nil, err
	}
	shared.local = local
	return shared, nil
}

// Local is the machine-local file beside this handle, or nil on a handle
// opened without one.
func (d *DB) Local() *DB { return d.local }

// LocalOrSelf is the file a machine-local reader binds: the machine-local file
// when this handle carries one, and the handle itself otherwise. Every
// exclusively machine-local surface binds through it rather than deciding per
// call site, and a handle opened without a local file keeps answering as it did.
//
// A shared-history reader must not call it: those rows mean something on every
// machine and belong on the shared file.
func (d *DB) LocalOrSelf() *DB {
	if d.local != nil {
		return d.local
	}
	return d
}

// SplitDone reports whether this handle's machine-local rows were moved to the
// file beside it. An older relevo did that and left the marker in the
// machine-local file, so a handle opened without one, or on files that were
// never split, reports false.
func (d *DB) SplitDone() bool {
	if d == nil {
		return false
	}
	local := d.Local()
	if local == nil {
		return false
	}
	_, ok, err := local.KVGet(splitKVKey)
	return err == nil && ok
}

// Origin is the installation id this handle scopes its own writes to, or ""
// when the installation id is unknown (tests, the peek runtime), where scoped
// reads match only empty-origin rows. A reader that tells this machine's rows
// from another installation's asks here, so the one place that knows stays the
// only place with the answer.
func (d *DB) Origin() string { return d.origin }

// Path is the file this handle is open on, the shared one when opened split. A
// driver handed a path rather than a handle -- the sync client -- reads it here
// rather than reconstructing a name that could disagree with the one open.
func (d *DB) Path() string { return d.path }
