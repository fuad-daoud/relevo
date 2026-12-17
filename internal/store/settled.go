package store

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// SaveRoundFiles saves every settled file of name's round and returns the rows that
// name them, for the transaction of the caller: the files are on the disk by then,
// and held. It is for a round that is closed or that the caller's transaction closes,
// because in an open one anything may still be written.
func (t *Tx) SaveRoundFiles(name string, round int) ([]db.RoundFile, error) {
	b, err := t.Load(name)
	if err != nil {
		return nil, err
	}
	return t.saveRound(b, round)
}

// saveRound is SaveRoundFiles for a binding that may not be stored yet: what a save
// is about to say of its gate, checks and consults is what counts.
func (t *Tx) saveRound(b Binding, round int) ([]db.RoundFile, error) {
	files, err := t.settledFiles(b, round)
	if err != nil {
		return nil, err
	}
	return t.putDisk(b.Name, files, false)
}

// closingRows saves the files of the rounds that saving b closes, which are those
// from round, the stored one, that b is through with, and returns their rows.
//
// A file that cannot be saved does not keep the round open: its working copy stays,
// and SaveSettled tries again.
func (t *Tx) closingRows(round int, b Binding) []db.RoundFile {
	if !b.closedRound(round) {
		return nil
	}
	onDisk, err := t.s.RoundsOnDisk(b.Name)
	if err != nil {
		slog.Warn("save: list the closed round's files", "binding", b.Name, "err", err)
		return nil
	}
	var rows []db.RoundFile
	for _, r := range onDisk {
		if r < round || !b.closedRound(r) {
			continue
		}
		saved, err := t.saveRound(b, r)
		if err != nil {
			slog.Warn("save: a closed round's files wait for the next pass", "binding", b.Name, "round", r, "err", err)
			continue
		}
		rows = append(rows, saved...)
	}
	return rows
}

// putBodies makes the rows of the files that bodies names, by path, say that instead of
// what was read from the disk. A row keeps its working copy's mtime, so the copy is
// compared again once it changes. A file without a row is one that has not settled, which
// SaveSettled reads later.
func (t *Tx) putBodies(name string, rows []db.RoundFile, bodies map[string][]byte) error {
	for path, body := range bodies {
		file, _ := roundFileRel(t.s.Dir(name), path)
		i := slices.IndexFunc(rows, func(f db.RoundFile) bool { return f.Name == file })
		if i < 0 {
			continue
		}
		files, err := t.files()
		if err != nil {
			return err
		}
		if rows[i].Hash, rows[i].Bytes, err = files.Put(bytes.NewReader(body)); err != nil {
			return err
		}
	}
	return nil
}

// SaveSettled saves what settled or changed in b's closed rounds since they were last
// saved, in one transaction for each round, and returns how many rounds that were.
// Working copies stay. One round that fails does not keep the others. A round whose last
// file was saved before is told of here, if that is still owed.
func (t *Tx) SaveSettled(b Binding) (int, error) {
	d, err := t.s.dbForWrite()
	if err != nil {
		return 0, err
	}
	cur, err := t.s.live(d, b.Name)
	if err != nil || cur == nil {
		return 0, err
	}
	rounds, err := t.roundsToSave(d, cur.row.ID, b)
	if err != nil {
		return 0, err
	}
	saved := 0
	var failed []error
	for _, round := range rounds {
		t.stripAgain(d, cur, round)
		rows, err := t.SaveRoundFiles(b.Name, round)
		if err == nil {
			err = t.saveFiles(d, cur, rows, true)
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("round %d: %w", round, err))
			continue
		}
		saved++
	}
	failed = append(failed, t.tellSettled(d, cur))
	return saved, errors.Join(failed...)
}

// roundsToSave returns b's closed rounds with a settled file to save. It reads no file,
// because it runs on every tick.
func (t *Tx) roundsToSave(d *db.DB, recordID string, b Binding) ([]int, error) {
	onDisk, err := t.s.RoundsOnDisk(b.Name)
	if err != nil {
		return nil, err
	}
	onDisk = slices.DeleteFunc(onDisk, func(round int) bool { return !b.closedRound(round) })
	if len(onDisk) == 0 {
		return nil, nil
	}
	list, err := d.RoundFileList(recordID)
	if err != nil {
		return nil, err
	}
	rows := make(map[string]db.RoundFile, len(list))
	for _, row := range list {
		rows[row.Name] = row
	}
	var rounds []int
	for _, round := range onDisk {
		files, err := t.settledFiles(b, round)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(files, func(f diskRoundFile) bool { return t.s.unsaved(b.Name, f, rows) }) {
			rounds = append(rounds, round)
		}
	}
	return rounds, nil
}

// quietAfter is how long a saved file that changed must go unwritten before it is saved
// again. Each save keeps the whole file once more, and something a runner left behind
// may write to one on every tick. The seal and the archive do not wait, as they are the
// last to see the file.
const quietAfter = time.Minute

// unsaved reports whether f has no row or is not what its row tells. A plant, a file
// that went away and one that cannot be opened are no reason to save: the save would
// leave it out, and the next pass would find the same.
func (s *Store) unsaved(binding string, f diskRoundFile, rows map[string]db.RoundFile) bool {
	info, ok, err := s.statDisk(binding, f.path)
	if err != nil || !ok {
		return false
	}
	row, known := rows[f.name]
	if known {
		touched, same := !row.MTime.Equal(info.ModTime()), row.Bytes == info.Size()
		// One that differs and that nobody wrote to is for stripAgain, and nothing to
		// wait for.
		if (!touched && same) || (touched && time.Since(info.ModTime()) < quietAfter) {
			return false
		}
	}
	return s.opens(binding, f.path)
}

// settledFiles returns the files of b's closed round that nothing can still write.
// Each of the others has one writer, and waits until that one has ended: the stream
// and the log rendered from it for the drain, a gate's, a check's and a consult's
// files for that process.
func (t *Tx) settledFiles(b Binding, round int) ([]diskRoundFile, error) {
	files, err := t.s.roundFilesOfDir(b.Name, round)
	if err != nil {
		return nil, err
	}
	checks, err := t.runningCheckLogs(b.Name, files)
	if err != nil {
		return nil, err
	}
	prefix := fmt.Sprintf("%03d-", round)
	var out []diskRoundFile
	for _, f := range files {
		if !checks[f.name] && !t.s.beingWritten(b, round, strings.TrimPrefix(f.name, prefix)) {
			out = append(out, f)
		}
	}
	return out, nil
}

// beingWritten reports whether the writer of round's file NNN-suffix, as far as b
// names it, has not ended.
func (s *Store) beingWritten(b Binding, round int, suffix string) bool {
	switch suffix {
	case "runner.jsonl", "builder.jsonl", "builder.log":
		return !s.StreamDrained(b, round)
	case "gate.log":
		return b.GateRun != nil && b.GateRun.Round == round
	case "served-check.log":
		return b.CheckRun != nil && !b.CheckRun.Settled() && b.CheckRun.Round == round
	}
	return slices.ContainsFunc(b.Consults, func(c Consult) bool {
		return c.Round == round && ConsultActive(c) && strings.HasPrefix(suffix, c.ID+"-")
	})
}

// runningCheckLogs returns the names, among files, of the logs that a chain's check
// or cleanup is writing. No binding names these, only the chain's own row does.
func (t *Tx) runningCheckLogs(binding string, files []diskRoundFile) (map[string]bool, error) {
	if !slices.ContainsFunc(files, func(f diskRoundFile) bool {
		return strings.HasSuffix(f.name, ".log") && (strings.Contains(f.name, "-check-") || strings.Contains(f.name, "-cleanup-"))
	}) {
		return nil, nil
	}
	open, err := t.ChainCheckOpen()
	if err != nil {
		return nil, err
	}
	running := map[string]bool{}
	for _, c := range open {
		if member, name, ok := t.s.bindingRelOf(c.Log); ok && member == binding {
			running[name] = true
		}
	}
	return running, nil
}
