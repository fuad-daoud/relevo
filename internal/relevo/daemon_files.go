package relevo

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
)

const filesSweepInterval = 24 * time.Hour

// filesSweptAtKey is in the database rather than in the Daemon, because a server has
// one short-lived Daemon for each owner over the one files folder.
const filesSweptAtKey = "files.swept_at"

// sweepFiles clears what abandoned saves left in the files folder, once a day.
func (d *Daemon) sweepFiles() {
	if d.rt.Store == nil {
		return
	}
	sdb, err := d.rt.Store.DB()
	if err != nil {
		slog.Warn("files sweep: open the store", "err", err)
		return
	}
	now := time.Now()
	if d.rt.Now != nil {
		now = d.rt.Now()
	}
	if swept, err := filesSweptAt(sdb); err != nil {
		slog.Warn("files sweep: read the last run", "err", err)
		return
	} else if now.Before(swept.Add(filesSweepInterval)) {
		return
	}
	// The attempt is what is recorded: a file that resists is tried again the next
	// day and not on every tick.
	raw, err := json.Marshal(now.UTC())
	if err == nil {
		err = sdb.KVPut(filesSweptAtKey, raw)
	}
	if err != nil {
		slog.Warn("files sweep: record this run", "err", err)
		return
	}
	// A folder that nothing was saved to yet is not there.
	if err := filestore.At(db.FilesDir(sdb.Dir())).Sweep(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("files sweep", "err", err)
	}
}

// filesSweptAt is the zero time when the folder was never swept, or when nobody can
// tell any more.
func filesSweptAt(kv db.KV) (time.Time, error) {
	raw, ok, err := kv.KVGet(filesSweptAtKey)
	if err != nil || !ok {
		return time.Time{}, err
	}
	var at time.Time
	if json.Unmarshal(raw, &at) != nil {
		return time.Time{}, nil
	}
	return at, nil
}
