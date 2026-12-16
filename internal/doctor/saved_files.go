package doctor

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/view"
)

// savedFilesCheck counts the files of rounds that are saved, those that no row names
// and those that are damaged. It reads every file whole, which is the only way to
// tell a damaged one.
//
// An unused file is no fault: a deleted binding leaves its files, and so does a save
// that died before its commit.
func savedFilesCheck(d *db.DB) Check {
	files := filestore.At(db.FilesDir(d.Dir()))
	var total, unused, damaged int
	var unusedBytes int64
	err := files.Walk(func(hash string, stored int64) error {
		total++
		used, err := d.FileUsed(hash)
		if err != nil {
			return err
		}
		if !used {
			unused++
			unusedBytes += stored
		}
		r, err := files.Open(hash)
		switch {
		case errors.Is(err, filestore.ErrDamaged):
			damaged++
		case errors.Is(err, filestore.ErrMissing):
			// It went away since the walk named it.
		case err != nil:
			return err
		default:
			_ = r.Close() // only read
		}
		return nil
	})
	// Nothing was ever saved where the folder is not there.
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Check{Name: "saved files", Severity: SevWarn, Detail: err.Error(), ProbeFailed: true}
	}
	c := Check{
		Name:     "saved files",
		Severity: SevOK,
		Detail:   fmt.Sprintf("%d file(s), %d damaged; no round names %d of them (%s)", total, damaged, unused, view.HumanBytes(unusedBytes)),
	}
	if damaged > 0 {
		c.Severity = SevWarn
		c.Detail += "; a damaged file is not shown, and only a copy of " + db.FilesDir(d.Dir()) + " brings it back"
	}
	return c
}
