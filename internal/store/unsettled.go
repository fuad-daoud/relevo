package store

import (
	"errors"
	"slices"

	"github.com/fuad-daoud/relevo/internal/db"
)

// closedRound reports whether b is through with a round. The database decides by the same
// rule whether an entry tells of a round as finished, so the two must agree.
func (b Binding) closedRound(round int) bool { return round < b.Round || b.State == StateDone }

// holdNews marks in w the closed rounds whose news has to wait. A round that closes is
// told at once, and all that comes after that once: by the daemon's pass, when the last
// file of the round is saved. So what anybody else adds to a closed round waits for the
// pass, be it one more line of its log for each step of a longer job, and the pass waits
// for the files.
func (t *Tx) holdNews(d *db.DB, w *bindingSave) error {
	rounds, err := d.RoundsOwing(w.id)
	if err != nil {
		return err
	}
	for _, e := range w.entries {
		rounds = append(rounds, e.Round)
	}
	for _, f := range w.files {
		rounds = append(rounds, f.Round)
	}
	for _, round := range cleanRounds(rounds) {
		if !w.b.closedRound(round) {
			continue
		}
		if !w.pass {
			w.unsettled = append(w.unsettled, round)
			continue
		}
		settled, err := t.settled(d, w, round)
		if err != nil {
			return err
		}
		if !settled {
			w.unsettled = append(w.unsettled, round)
		}
	}
	return nil
}

// settled reports whether every file that w's round will have is saved, or is saved by w.
func (t *Tx) settled(d *db.DB, w *bindingSave, round int) (bool, error) {
	if t.s.hasWriter(w.b, round) {
		return false, nil
	}
	files, err := t.s.roundFilesOfDir(w.b.Name, round)
	if err != nil || len(files) == 0 {
		return err == nil, err
	}
	running, err := t.runningCheckLogs(w.b.Name, files)
	if err != nil || len(running) > 0 {
		return false, err
	}
	list, err := d.RoundFilesOf(w.id, round)
	if err != nil {
		return false, err
	}
	rows := make(map[string]db.RoundFile, len(list))
	for _, row := range append(list, w.files...) {
		rows[row.Name] = row
	}
	return !slices.ContainsFunc(files, func(f diskRoundFile) bool { return t.s.unsaved(w.b.Name, f, rows) }), nil
}

// hasWriter reports whether something that b names may still write a file of a round,
// also one that is not there yet.
func (s *Store) hasWriter(b Binding, round int) bool {
	return !s.StreamDrained(b, round) ||
		(b.GateRun != nil && b.GateRun.Round == round) ||
		(b.CheckRun != nil && !b.CheckRun.Settled() && b.CheckRun.Round == round) ||
		slices.ContainsFunc(b.Consults, func(c Consult) bool { return c.Round == round && ConsultActive(c) })
}

// tellSettled tells of the rounds that news was owed of and whose last file is saved.
func (t *Tx) tellSettled(d *db.DB, cur *stored) error {
	owing, err := d.RoundsOwing(cur.row.ID)
	if err != nil {
		return err
	}
	save := bindingSave{s: t.s, id: cur.row.ID, cur: cur, b: cur.b, pass: true}
	var failed []error
	for _, round := range owing {
		settled, err := t.settled(d, &save, round)
		failed = append(failed, err)
		if err == nil && settled {
			save.settled = append(save.settled, round)
		}
	}
	if len(save.settled) > 0 {
		failed = append(failed, t.commitSave(d, &save))
	}
	return errors.Join(failed...)
}

// commitSave writes a save that is prepared.
func (t *Tx) commitSave(d *db.DB, save *bindingSave) error {
	if err := t.holdNews(d, save); err != nil {
		return err
	}
	return d.Tx(save.commit)
}
