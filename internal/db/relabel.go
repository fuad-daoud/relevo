package db

// Sets the feature label on finished bindings. Reading and writing are
// separate phases so a refusal or a dry run is the plan alone and cannot reach
// a write.

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ErrRelabelRefused reports ids the batch cannot touch: unknown, or owned by
// another installation. Nothing is written when it is returned.
var ErrRelabelRefused = errors.New("relabel refused")

// RelabelEntry names one binding id and the label it should carry; Line is the
// 1-based input line, for the refusal text.
type RelabelEntry struct {
	ID, Feature string
	Line        int
}

type RelabelParams struct {
	Entries   []RelabelEntry
	Overwrite bool
	DryRun    bool
}

// RelabelChange is one binding a run changes, or in a dry run would change.
// Old is empty when the binding had no label.
type RelabelChange struct {
	ID, Name, Old, New string
}

// RelabelCounts is what the run changed, or in a dry run what it would.
type RelabelCounts struct {
	DryRun           bool            `json:"dry_run"`
	Requested        int             `json:"requested"`
	Labelled         int             `json:"labelled"`
	Unchanged        int             `json:"unchanged"`
	SkippedLabelled  int             `json:"skipped_labelled"`
	RecordsRewritten int             `json:"records_rewritten"`
	Changes          []RelabelChange `json:"-"`
}

type relabelWrite struct{ id, feature string }

func (d *DB) Relabel(p RelabelParams) (counts RelabelCounts, err error) {
	err = d.Tx(func(t *Tx) error {
		counts, err = t.Relabel(p)
		return err
	})
	return counts, err
}

// Relabel plans the whole run from reads, then applies it only when the params
// are not a dry run.
func (t *Tx) Relabel(p RelabelParams) (RelabelCounts, error) {
	counts, writes, err := t.planRelabel(p)
	if err != nil {
		return RelabelCounts{}, err
	}
	if p.DryRun {
		return counts, nil
	}
	for _, w := range writes {
		if err := t.BindingRelabel(w.id, nil, nil, &w.feature, nil); err != nil {
			return RelabelCounts{}, err
		}
	}
	return counts, nil
}

type relabelBinding struct{ name, feature, machine, doc string }

func (t *Tx) planRelabel(p RelabelParams) (RelabelCounts, []relabelWrite, error) {
	counts := RelabelCounts{DryRun: p.DryRun, Requested: len(p.Entries)}
	found := make([]relabelBinding, len(p.Entries))
	var refusals []string
	for i, e := range p.Entries {
		b, refusal, err := t.relabelLookup(e)
		if err != nil {
			return counts, nil, err
		}
		if refusal != "" {
			refusals = append(refusals, refusal)
		}
		found[i] = b
	}
	if len(refusals) > 0 {
		return counts, nil, fmt.Errorf("db: relabel: %w: %s", ErrRelabelRefused, strings.Join(refusals, "; "))
	}
	var writes []relabelWrite
	for i, e := range p.Entries {
		b := found[i]
		switch {
		case b.feature == e.Feature:
			counts.Unchanged++
			continue
		case b.feature != "" && !p.Overwrite:
			counts.SkippedLabelled++
			continue
		}
		counts.Labelled++
		if string(relabelDoc([]byte(b.doc), nil, &e.Feature, nil)) != b.doc {
			counts.RecordsRewritten++
		}
		writes = append(writes, relabelWrite{e.ID, e.Feature})
		counts.Changes = append(counts.Changes, RelabelChange{ID: e.ID, Name: b.name, Old: b.feature, New: e.Feature})
	}
	return counts, writes, nil
}

func (t *Tx) relabelLookup(e RelabelEntry) (relabelBinding, string, error) {
	var b relabelBinding
	err := t.queryRow(`SELECT name, feature, machine, doc FROM binding WHERE id = ?`, e.ID).
		Scan(&b.name, orEmpty{&b.feature}, &b.machine, &b.doc)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return b, fmt.Sprintf("line %d: unknown id %s", e.Line, e.ID), nil
	case err != nil:
		return b, "", fmt.Errorf("db: relabel: read binding %s: %w", e.ID, mapBusy(err))
	case b.machine != t.machine:
		return b, fmt.Sprintf("line %d: id %s belongs to machine %s", e.Line, e.ID, b.machine), nil
	}
	return b, "", nil
}
