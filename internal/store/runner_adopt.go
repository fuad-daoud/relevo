package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/spawn"
)

// RunnerOrphaned reports whether the binding a start was for is gone, or the check has
// been ended.
func (t *Tx) RunnerOrphaned(r Runner) (bool, error) {
	if r.Check != nil {
		c, err := t.s.chain(r.Chain)
		if errors.Is(err, ErrNotFound) {
			return true, nil
		}
		if err != nil || c.ID != r.key.Binding {
			return err == nil, err
		}
		row, ok, err := t.checkOf(r)
		return err == nil && (!ok || chainCheckEnded(row)), err
	}
	d, err := t.s.dbForWrite()
	if err != nil {
		return false, err
	}
	id, err := t.s.liveID(d, r.Binding.Name)
	return err == nil && id != r.key.Binding, err
}

func (t *Tx) checkOf(r Runner) (db.ChainCheckRow, bool, error) {
	d, err := t.s.dbForWrite()
	if err != nil {
		return db.ChainCheckRow{}, false, err
	}
	return d.ChainCheckGet(r.key.Binding, r.key.Round)
}

// ErrStartOutdated reports that the record has moved on since a start, so that its
// process belongs to nothing any more.
var ErrStartOutdated = errors.New("the start is outdated")

// RunnerAdopt saves what the caller of a start would have, with the process that was
// found for it. A record that names the process already is left as it is.
func (t *Tx) RunnerAdopt(r Runner, pid int, startedAt int64) error {
	if err := t.adopt(r, pid, startedAt); err != nil {
		return err
	}
	t.holdsNothing(r.key)
	return nil
}

func (t *Tx) adopt(r Runner, pid int, startedAt int64) error {
	if gone, err := t.RunnerOrphaned(r); err != nil {
		return err
	} else if gone {
		return ErrStartOutdated
	}
	p := processRef{PID: pid, StartedAt: startedAt}
	if r.Check != nil {
		return t.adoptCheck(r, p)
	}
	d, err := t.s.dbForWrite()
	if err != nil {
		return err
	}
	cur, err := t.s.live(d, r.Binding.Name)
	if err != nil {
		return err
	}
	switch now := processOf(cur.b, r.Part); {
	case r.namedBy(now, p):
		return d.RunnerSettled(r.key, now.PID, now.StartedAt)
	case now != r.was, cur.b.Round != r.base.Round, cur.b.State == StateDone:
		return ErrStartOutdated
	}
	b, err := onto(cur.b, *r.base, *r.Binding)
	if err != nil {
		return err
	}
	if b, err = withProcess(b, r.Part, p); err != nil {
		return err
	}
	// The save settles the row, as every other does.
	return t.SaveWithLog(b, r.Entries...)
}

// namedBy reports whether the record names the process of the start: now is what it
// names, and p what was found.
func (r Runner) namedBy(now, p processRef) bool {
	return now != r.was && now.PID != 0 && (now.same(p) || p.PID == spawn.EndedPID)
}

func (t *Tx) adoptCheck(r Runner, p processRef) error {
	// RunnerAdopt has found the check to be there and not ended.
	cur, _, err := t.checkOf(r)
	if err != nil {
		return err
	}
	switch now := (processRef{PID: cur.PID, StartedAt: cur.StartedAt}); {
	case r.namedBy(now, p):
		return t.s.withRunners(func(d *db.DB) error { return d.RunnerSettled(r.key, now.PID, now.StartedAt) })
	case now != r.was:
		return ErrStartOutdated
	}
	row := *r.Check
	row.PID, row.StartedAt, row.Result = p.PID, p.StartedAt, ""
	return t.putChainCheck(row)
}

// waitFields are the keys a halt writes into a binding's document. A start that goes on
// ends the halt it waited in, so for these it is never asked what changed meanwhile.
var waitFields = []string{"state", "halt", "halt_at", "halt_notified_round", "owed_halt", "remote_halt_kind"}

// onto returns want, which a start was about to save over base, with what the record has
// become since: a binding can wait for days, and a person may give it another feature, gate
// or MasterMind in that time. A field the start itself changed tells how the process
// was started, so there the start's value stands.
func onto(now, base, want Binding) (Binding, error) {
	docs := make([]map[string]json.RawMessage, 3)
	for i, b := range []Binding{now, base, want} {
		raw, err := json.Marshal(b)
		if err == nil {
			err = json.Unmarshal(raw, &docs[i])
		}
		if err != nil {
			return want, fmt.Errorf("compare the start of %q with its record: %w", want.Name, err)
		}
	}
	current, before, out := docs[0], docs[1], docs[2]
	// A key that is missing has the empty value, so both ways of changing are seen.
	for _, doc := range docs[:2] {
		for k := range doc {
			if slices.Contains(waitFields, k) || bytes.Equal(current[k], before[k]) || !bytes.Equal(out[k], before[k]) {
				continue
			}
			if v, ok := current[k]; ok {
				out[k] = v
			} else {
				delete(out, k)
			}
		}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return want, fmt.Errorf("encode the start of %q: %w", want.Name, err)
	}
	var merged Binding
	if err := json.Unmarshal(raw, &merged); err != nil {
		return want, fmt.Errorf("decode the start of %q: %w", want.Name, err)
	}
	return merged, nil
}
