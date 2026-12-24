package convert

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/proc"
	"github.com/fuad-daoud/relevo/internal/spawn"
)

// oldProcess is a process as a record of v0.27.3 names it.
type oldProcess struct {
	Mode      string `json:"mode"`
	PID       int    `json:"pid"`
	StartedAt int64  `json:"started_at"`
	Server    string `json:"server"`
	Result    string `json:"result"`
}

// oldWork is what of a record says whether something works on its round. A key that
// changed its name has both.
type oldWork struct {
	Round    int         `json:"round"`
	State    string      `json:"state"`
	Runner   *oldProcess `json:"runner"`
	Builder  *oldProcess `json:"builder"`
	GateRun  *oldProcess `json:"gate_run"`
	CheckRun *oldProcess `json:"check_run"`
	Consults []struct {
		State    string     `json:"state"`
		Endpoint oldProcess `json:"endpoint"`
	} `json:"consults"`
}

// beside are the processes that work on a round beside its runner, or after it.
func (w oldWork) beside() (all []oldProcess) {
	if w.GateRun != nil {
		all = append(all, *w.GateRun)
	}
	if w.CheckRun != nil && w.CheckRun.Result == "" {
		all = append(all, *w.CheckRun)
	}
	for _, c := range w.Consults {
		if c.State == "spawning" || c.State == "running" {
			all = append(all, c.Endpoint)
		}
	}
	return all
}

func (w oldWork) runner() *oldProcess {
	if w.Runner != nil {
		return w.Runner
	}
	return w.Builder
}

// running names the rounds and chains of this machine that something works on. Each would
// go on in the old files while they are converted.
//
// Where the old version runs, whatever it has not finished counts, as it can start the next
// process at any moment. Where it does not, as after a restart of the machine, only a
// process that is alive does: nobody would ever finish the rest, and the new version goes
// on with it as the old one would have. What runs on a server goes on either way.
func (o Options) running(ctx context.Context, old *oldReader, atWork bool) ([]string, error) {
	open, err := old.openRounds(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	if _, err := old.each(ctx, "binding_record", func(row oldRow) error {
		c := cellReader{row: row}
		id, name, owner, raw := c.text("id"), c.text("name"), c.text("owner"), c.text("record_json")
		if c.err != nil || old.machineOf(row) != old.self || c.optional("archived_at") != "" {
			return c.err
		}
		var w oldWork
		if err := json.Unmarshal([]byte(raw), &w); err != nil {
			return fmt.Errorf("read the record of binding %s: %w: %w", name, errOldValue, err)
		}
		works, err := o.works(ctx, w, open[roundOf{id, w.Round}], atWork)
		if err != nil {
			return fmt.Errorf("look whether binding %s runs: %w", name, err)
		}
		if works {
			names = append(names, describe(name, owner, w))
		}
		return nil
	}); err != nil {
		return nil, err
	}
	chains, err := old.runningChains(ctx, atWork)
	return append(names, chains...), err
}

func describe(name, owner string, w oldWork) string {
	text := fmt.Sprintf("%s round %d", name, w.Round)
	if p := w.runner(); p != nil && p.Mode == "remote" && p.Server != "" {
		text += " on " + p.Server
	}
	if owner != "" {
		text += " of a client"
	}
	return text
}

func (o Options) works(ctx context.Context, w oldWork, open, atWork bool) (bool, error) {
	if w.State == "done" {
		return false, nil
	}
	if r := w.runner(); r != nil && r.Mode == "remote" {
		return open && w.State == "active", nil
	}
	all := w.beside()
	if atWork && (open && w.State == "active" || len(all) > 0) {
		return true, nil
	}
	if r := w.runner(); r != nil {
		all = append(all, *r)
	}
	for _, p := range all {
		if p.PID <= 0 {
			continue
		}
		if alive, err := o.alive(ctx, p.PID, time.Unix(p.StartedAt, 0)); err != nil || alive {
			return alive, err
		}
	}
	return false, nil
}

// alive reports whether pid is still the process that started then.
func (o Options) alive(ctx context.Context, pid int, started time.Time) (bool, error) {
	return proc.New().Alive(ctx, spawn.ProcHandle{PID: pid, StartedAt: started})
}

type roundOf struct {
	record string
	round  int
}

// openRounds are the rounds that were sent and have no report yet.
func (r *oldReader) openRounds(ctx context.Context) (map[roundOf]bool, error) {
	sent, reported := map[roundOf]bool{}, map[roundOf]bool{}
	if _, err := r.each(ctx, "binding_event", func(row oldRow) error {
		c := cellReader{row: row}
		kind, direction := c.text("kind"), c.text("direction")
		at := roundOf{c.text("record_id"), int(c.integer("round"))}
		switch {
		case slices.Contains([]string{"prompt", "plan"}, kind) && slices.Contains([]string{toRunner, toBuilder}, direction):
			if !isNudge(c.text("entry_json")) {
				sent[at] = true
			}
		case kind == "report" && direction == "to_planner":
			reported[at] = true
		}
		return c.err
	}); err != nil {
		return nil, err
	}
	for at := range reported {
		delete(sent, at)
	}
	return sent, nil
}

// isNudge reports an entry that only reminded a runner. An entry that cannot be read
// counts as one that sent the round.
func isNudge(entry string) bool {
	var e struct {
		Note string `json:"note"`
	}
	return json.Unmarshal([]byte(entry), &e) == nil && e.Note == "nudge"
}

// runningChains are the chains between two of their rounds too. One of a server goes on
// there whatever runs here.
func (r *oldReader) runningChains(ctx context.Context, atWork bool) (names []string, err error) {
	_, err = r.each(ctx, "chains", func(row oldRow) error {
		c := cellReader{row: row}
		if c.text("status") == "running" && r.machineOf(row) == r.self && (atWork || c.optional("server") != "") {
			names = append(names, "chain "+c.text("name"))
		}
		return c.err
	})
	return names, err
}

// servedBindings are the clients' bindings this machine has, by their ids.
func (r *oldReader) servedBindings(ctx context.Context) (ids []string, err error) {
	_, err = r.each(ctx, "binding_record", func(row oldRow) error {
		c := cellReader{row: row}
		if c.text("owner") != "" && r.machineOf(row) == r.self && c.optional("archived_at") == "" {
			ids = append(ids, c.text("id"))
		}
		return c.err
	})
	return ids, err
}
