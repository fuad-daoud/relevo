package relevo

import (
	"context"
	"encoding/json"
	"fmt"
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

	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		return tx.CreateChain(row, built)
	}); err != nil {
		return row, err
	}
	bodies := make([][]byte, len(plan.req.Plans))
	for i, p := range plan.req.Plans {
		bodies[i] = []byte(p)
	}
	if err := chainCopyPlans(rt, row.Name, bodies); err != nil {
		return row, fmt.Errorf("chain %q started, but copying its plans failed: %w", row.Name, err)
	}
	if err := chainRunStartActions(ctx, rt, row.Name, plan.def, start, acts); err != nil {
		return row, fmt.Errorf("chain %q started, but plan 1 could not be handed to %s: %w", row.Name, row.Name, err)
	}
	// The start actions opened the first round, so the store's row is the one
	// that names it.
	if current, cerr := rt.Store.Chain(row.Name); cerr == nil {
		row = current
	}
	return row, nil
}
