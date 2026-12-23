package machinesync

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/store"
)

// round stores what an entry says of a round. Its row follows what the machine said last, and
// its log and files what it said last of its end: a binding that was done can go on in the same
// round, and then the end that was told of is still the last one there is.
func (r *receiver) round(t *db.Tx) error {
	id, n, err := roundOf(r.e)
	if err != nil {
		return err
	}
	var v entry.Round
	if err := decode(r.e, &v); err != nil {
		return err
	}
	log, err := r.readLog(n, v)
	if err != nil {
		return err
	}
	if len(r.later) == 0 {
		if err := t.RoundArrive(r.machine, id, n, v.Row); err != nil {
			return err
		}
	}
	if !ended(r.e) || slices.ContainsFunc(r.later, ended) {
		return nil
	}
	return t.LogArrive(r.machine, id, n, log)
}

// ended reports whether an entry about a round tells of its end.
func ended(e entry.Entry) bool {
	var v entry.Round
	return json.Unmarshal(e.Value, &v) == nil && (v.Phase == entry.PhaseFinished || v.Phase == entry.PhaseLater)
}

func roundOf(e entry.Entry) (binding string, n int, err error) {
	binding, number, _ := strings.Cut(e.Key, "/")
	n, err = strconv.Atoi(number)
	if err != nil || n < 1 || strconv.Itoa(n) != number {
		return "", 0, invalid("%q is no round", e.Key)
	}
	return binding, n, nil
}

func (r *receiver) readLog(n int, v entry.Round) (log db.ArrivedLog, err error) {
	for _, said := range v.Events {
		ev, err := store.ArrivedEvent(n, said.Seq, string(said.Entry))
		if err != nil {
			return log, errors.Join(invalid("event %d of round %s", said.Seq, r.e.Key), err)
		}
		log.Events = append(log.Events, ev)
	}
	for _, f := range v.Files {
		at, err := time.Parse(time.RFC3339Nano, f.MTime)
		if err != nil {
			return log, invalid("file %q of round %s: %w", f.Name, r.e.Key, err)
		}
		file := db.RoundFile{Name: f.Name, Round: n, Hash: f.Hash, Bytes: f.Bytes, MTime: at}
		if err := store.CheckRoundFile(file); err != nil {
			return log, invalid("round %s: %w", r.e.Key, err)
		}
		// Whoever sent the entry was asked for the files that it names itself, and of no
		// other one anybody has looked whether it is here.
		if !slices.Contains(r.e.Files, f.Hash) {
			return log, invalid("round %s has a file %q that its entry does not name", r.e.Key, f.Name)
		}
		log.Files = append(log.Files, file)
	}
	return log, nil
}
