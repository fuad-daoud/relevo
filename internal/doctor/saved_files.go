package doctor

import (
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/machinesync"
	"github.com/fuad-daoud/relevo/internal/view"
)

// savedFilesCheck counts the files of rounds that are saved, those that no row names, and those
// that are damaged or missing. It reads every file whole, which is the only way to tell a damaged
// one. What is lost here is noted, for the next exchange with another machine to look for it.
//
// An unused file is no fault: a deleted binding leaves its files, and so does a save
// that died before its commit.
func savedFilesCheck(d *db.DB) Check {
	files := filestore.At(db.FilesDir(d.Dir()))
	var total, unused, damaged int
	var unusedBytes int64
	var lost []string
	// A file is saved before its row, so each of these has to be found.
	named, namedErr := d.NamedFiles()
	seen := map[string]bool{}
	err := files.Walk(func(hash string, stored int64) error {
		total++
		seen[hash] = true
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
			lost = append(lost, hash)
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
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err = errors.Join(err, namedErr); err != nil {
		return Check{Name: "saved files", Severity: SevWarn, Detail: err.Error(), ProbeFailed: true}
	}
	c := Check{
		Name:     "saved files",
		Severity: SevOK,
		Detail:   fmt.Sprintf("%d file(s), %d damaged; no round names %d of them (%s)", total, damaged, unused, view.HumanBytes(unusedBytes)),
	}
	missing, what := 0, "damaged"
	for _, hash := range named {
		if !seen[hash] {
			missing++
			lost = append(lost, hash)
		}
	}
	if missing > 0 {
		c.Detail += fmt.Sprintf("; %d that rounds name are missing", missing)
		what = "damaged or missing"
	}
	if len(lost) > 0 {
		c.Severity = SevWarn
		c.Detail += "; a " + what + " file is not shown, and " + bringsBack(d, lost)
	}
	return c
}

// bringsBack says how lost files come back, and has the exchanges look for them where there is
// another machine. Which of too many are looked for is left to chance, so that those which no
// machine has do not take the place of the others every time.
func bringsBack(d *db.DB, lost []string) string {
	peers, err := d.Peers()
	if err == nil && len(peers) > 0 {
		rand.Shuffle(len(lost), func(i, j int) { lost[i], lost[j] = lost[j], lost[i] })
		err = machinesync.Want(d, lost...)
	}
	if err != nil || len(peers) == 0 {
		return "only a copy of " + db.FilesDir(d.Dir()) + " brings it back"
	}
	out := "the next exchange with another machine brings it back if that one has it"
	if len(lost) > machinesync.MaxWanted {
		out += fmt.Sprintf("; %d of the %d are looked for now, and others each time doctor runs", machinesync.MaxWanted, len(lost))
	}
	return out
}
