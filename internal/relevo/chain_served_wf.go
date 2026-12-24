package relevo

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// chainSettingsOfParams is the settings def's params say, for a chain whose
// sender resolved them: the definition is the one place it sent them.
func chainSettingsOfParams(def workflow.Definition) chain.Settings {
	text := func(param string) string {
		if !chain.HasParam(def, param) {
			return ""
		}
		return workflow.RenderParams(def, "{{params."+param+"}}")
	}
	// A param that is no number was refused when the definition was read.
	number := func(param string) int { n, _ := strconv.Atoi(text(param)); return n }
	return chain.Settings{
		MaxCorrections: number("max_corrections"),
		ReviewerActor:  text("reviewer"),
		PlannerActor:   text("planner"),
		SecurityActor:  text("security"),
		Security:       text("scan") == "true",
		Gate:           text("gate"),
		Regate:         number("regate"),
	}
}

// servedChainEngineCreate writes the engine half of a served create: the
// resolved definition and start state on the row, the row and every member
// created atomically, the plan copies, and the start actions, so plan 1 is
// queued for the server's admit. It returns the row as the store now holds
// it.
func servedChainEngineCreate(ctx context.Context, rt Runtime, plan ServedChainPlan, row db.ChainRow, built []store.Binding, planPaths []string) (db.ChainRow, error) {
	plan.def = workflow.PruneEmptyCleanup(plan.def)
	defJSON, err := json.Marshal(plan.def)
	if err != nil {
		return row, fmt.Errorf("encode chain workflow: %w", err)
	}
	start, acts := workflow.Start(plan.def, workflow.StartInputs{Plans: planPaths})
	start.Starting = chainResumeStarting(start, acts, false)
	stateJSON, err := json.Marshal(start)
	if err != nil {
		return row, fmt.Errorf("encode chain state: %w", err)
	}
	row.WorkflowJSON = defJSON
	row.StateJSON = stateJSON
	row.Status = string(start.Status)
	row.Plans = len(planPaths)
	row.Plan = 1
	applyChainLegacy(&row, plan.def, start)

	bodies := make([][]byte, len(plan.req.Plans))
	for i, p := range plan.req.Plans {
		bodies[i] = []byte(p)
	}
	// One lock, as a local start takes: a daemon that saw the marked row before its
	// start would make that start too.
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		if err := chainCopyPlans(rt, row.Name, bodies); err != nil {
			return fmt.Errorf("copy the plans of chain %q: %w", row.Name, err)
		}
		if err := tx.CreateChain(row, built); err != nil {
			chainRemovePlans(rt, row.Name, len(bodies))
			return err
		}
		saved, err := tx.Chain(row.Name)
		if err == nil {
			err = chainRunStartActions(ctx, rt, tx, saved, plan.def, start, acts)
		}
		if err != nil {
			// No error to the caller, who would take away the worktree of a chain that is saved.
			slog.Error("served chain not started", "err", chainStartFailedOnceSaved(ctx, rt, tx, row.Name, err))
		}
		return nil
	}); err != nil {
		return row, err
	}
	// The start actions opened the first round, so the store's row is the one
	// that names it.
	if current, cerr := rt.Store.Chain(row.Name); cerr == nil {
		row = current
	}
	return row, nil
}

// chainRunStartActions runs a start's actions under the caller's lock, after the row
// exists. start is the state the row was saved with, its first start marked.
func chainRunStartActions(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, def workflow.Definition, start workflow.State, acts []workflow.Action) error {
	next := start
	next.Starting = nil
	for _, act := range acts {
		if err := chainRunAction(ctx, rt, tx, c, def, start, &next, workflow.Event{}, act); err != nil {
			return err
		}
	}
	return nil
}
