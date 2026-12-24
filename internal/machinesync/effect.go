package machinesync

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
)

// What an entry does to the rows. A machine alone writes its bindings, rounds and chains,
// and what it said last of one holds. An item of the settings, a limit and a project anyone
// may edit, and the newest edit holds. So the rows follow from which entries are here, and
// not from the order they came in.

var applied = Outcome{State: Applied}

func invalid(format string, args ...any) error {
	return fmt.Errorf(format+": %w", append(args, db.ErrInvalid)...)
}

func decode(e entry.Entry, into any) error {
	if err := json.Unmarshal(e.Value, into); err != nil {
		return invalid("the value of %s %s: %w", e.Kind, e.Key, err)
	}
	return nil
}

// effect does what the entry says. The entry is stored already.
func (r *receiver) effect(t *db.Tx) (Outcome, error) {
	switch r.e.Kind {
	case entry.KindSetting:
		return r.setting(t)
	case entry.KindLimit:
		var v entry.Limit
		if err := decode(r.e, &v); err != nil {
			return Outcome{}, err
		}
		if why, err := r.ahead(t, v.Stamp); err != nil || why != "" {
			return Outcome{State: Kept, Reason: why}, err
		}
		return applied, t.LimitArrive(r.machine, r.e, v)
	case entry.KindProject:
		var v entry.Project
		if err := decode(r.e, &v); err != nil {
			return Outcome{}, err
		}
		if why, err := r.ahead(t, v.Stamp); err != nil || why != "" {
			return Outcome{State: Kept, Reason: why}, err
		}
		return applied, t.ProjectArrive(r.machine, r.e, v)
	case entry.KindMachine:
		var v entry.Machine
		if err := decode(r.e, &v); err != nil {
			return Outcome{}, err
		}
		return applied, t.MachineArrive(r.machine, r.key, r.e, v)
	case entry.KindRound:
		return applied, r.round(t)
	case entry.KindBinding, entry.KindChain:
		return applied, r.named(t)
	}
	return Outcome{State: Kept, Reason: fmt.Sprintf("this version knows no %q", r.e.Kind)}, nil
}

// setting stores an edit of the settings when it is the newest one of its item.
func (r *receiver) setting(t *db.Tx) (Outcome, error) {
	var v entry.Setting
	if err := decode(r.e, &v); err != nil {
		return Outcome{}, err
	}
	if v.Removed != (v.Value == "") {
		return Outcome{}, invalid("setting %s is neither there nor removed", r.e.Key)
	}
	var value json.RawMessage
	if !v.Removed {
		value = json.RawMessage(v.Value)
	}
	name, err := r.name(t)
	if err != nil {
		return Outcome{}, err
	}
	why, err := r.ahead(t, v.Stamp)
	if err != nil {
		return Outcome{}, err
	}
	doc := r.Config.Doc()
	if why != "" {
		_, err := doc.LoseIn(t, r.e.Key, value, name, why)
		return Outcome{State: Kept, Reason: why}, err
	}
	if err := touch(t, r.e.Key); err != nil {
		return Outcome{}, err
	}
	stored, held, err := t.Setting(r.e.Key)
	if err != nil {
		return Outcome{}, err
	}
	if held && (entry.Edit{Stamp: stored.Stamp, Machine: stored.Machine}).Newer(entry.Edit{Stamp: v.Stamp, Machine: r.machine}) {
		return applied, nil
	}
	refusal, err := doc.ApplyIn(t, r.e.Key, value, config.Arrival{Stamp: v.Stamp, Machine: r.machine, Label: name})
	if err != nil || refusal == nil {
		return applied, err
	}
	// It lost for now. A version that can read it takes it up again, see Resume.
	_, err = doc.LoseIn(t, r.e.Key, value, name, refusal.Error())
	return Outcome{State: Kept, Reason: refusal.Error()}, err
}

// named stores a binding or a chain.
func (r *receiver) named(t *db.Tx) error {
	if r.e.Kind == entry.KindChain {
		var v entry.Chain
		if err := decode(r.e, &v); err != nil {
			return err
		}
		if err := plainName(v.Name); err != nil {
			return err
		}
		return t.ChainArrive(r.machine, r.e, v)
	}
	var v entry.Binding
	if err := decode(r.e, &v); err != nil {
		return err
	}
	if err := plainName(v.Name); err != nil {
		return err
	}
	return t.BindingArrive(r.machine, r.e, v)
}

// plainName refuses a name that could be taken for a path, or for the name of another
// machine's: those are shown with the machine and a slash before them.
func plainName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return invalid("%q is no name", name)
	}
	return nil
}
