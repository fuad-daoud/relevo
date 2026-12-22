package relevo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// chainFlowSend renders a run step's seed and starts the member's round. A
// member that cannot start halts the chain with its own reason.
func chainFlowSend(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, def workflow.Definition, before workflow.State, next *workflow.State, ev workflow.Event, act workflow.Action) error {
	name, err := chainFlowMemberName(tx, c, act.Actor)
	if err != nil {
		return err
	}
	text, err := chainRenderSeed(rt, tx, c, def, *next, act.Seed)
	if err != nil {
		return err
	}
	return chainFlowSendText(ctx, rt, tx, c, def, before, next, ev, act, name, text)
}

// chainFlowSendText starts a member round with the text it is handed: the
// rendered seed, or the staged prompt for a resume re-sending a round under
// way. A round that a relevo died in the start of is taken as it is. A member that
// cannot start halts the chain with its own reason.
func chainFlowSendText(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, def workflow.Definition, before workflow.State, next *workflow.State, ev workflow.Event, act workflow.Action, name, text string) error {
	member, err := tx.Load(name)
	if err != nil {
		return err
	}
	sent, started, err := chainStartedRound(tx, name, before, act)
	if err != nil {
		return err
	}
	if !started {
		if err := chainMarkStart(tx, c, ev, workflow.Awaiting{Step: act.Step, Member: act.Actor, Round: member.Round}); err != nil {
			return err
		}
		sent, err = chainSendMember(ctx, rt, tx, member, text)
	}
	if err != nil {
		next.Status = workflow.StatusHalted
		// A member whose actor was deleted after the start names the resume
		// that swaps in another: this reason is the one wait and status print.
		reason := fmt.Sprintf("member %s could not start: %v", name, err)
		next.Reason = chainDeletedActorHalt(chain.PartOf(c, name), c.Name, member.WriterRole(), err, reason)
		return chainTerminalWF(ctx, rt, tx, c, def, before, *next, ev, workflow.Action{Kind: workflow.ActionHalt, Reason: next.Reason})
	}
	next.Awaiting.Round = sent.Round
	// A resume's needs_you row names the round the resume sent, so the trace
	// records the round the member was handed.
	if ev.Kind == workflow.EventNeedsYou {
		ev.Round = sent.Round
	}
	// A send that opens a plan records the commit it began at, so the plan's
	// review can diff its whole span.
	if chainFlowPlanStart(def, before, act.Step) {
		c.PlanStartCommit = sent.RoundBaselineHead
	}
	if err := chainSaveFlow(rt, tx, c, def, before, *next, ev, act, name); err != nil || !started || member.Round == sent.Round {
		return err
	}
	// The round that was taken has closed while the chain waited for a human, so no close
	// of it will come.
	return chainFeedClosedRound(ctx, rt, tx, c.Name, name, sent.Round)
}

func chainFeedClosedRound(ctx context.Context, rt Runtime, tx *store.Tx, name, member string, round int) error {
	c, err := tx.Chain(name)
	if err != nil {
		return err
	}
	entry, ok := memberReportEntry(tx, member, round)
	if !ok {
		return fmt.Errorf("%s: round %d has closed without an entry", member, round)
	}
	// No report is an answer of its own to a close.
	body, err := rt.Store.ReadFile(entry.Path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	ev, err := chainRoundCloseEvent(ctx, rt, tx, c, member, entry, body)
	if err != nil {
		return err
	}
	return chainAdvance(ctx, rt, tx, c, *ev)
}

// chainFixSeedName is the shipped seed the fix planner renders; the send
// after it opens a new plan scope.
const chainFixSeedName = "shipped:fix"

// chainFlowPlanStart reports whether a send opens a plan.
func chainFlowPlanStart(def workflow.Definition, before workflow.State, step string) bool {
	for _, s := range def.Steps {
		if s.ForEach != "plans" {
			continue
		}
		if t, ok := s.On["next"]; ok && t.Kind == workflow.TargetStep && t.Step == step {
			return true
		}
	}
	prev, ok := def.Steps[before.At]
	return ok && prev.Seed == chainFixSeedName
}
