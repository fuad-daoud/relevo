package relevo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// ErrNotAChain is `show --trace`'s refusal of a name that is not a chain.
var ErrNotAChain = errors.New("not a chain")

// ChainTraceDoc is one chain's state and its ordered trace.
type ChainTraceDoc struct {
	Name        string
	Status      string
	Phase       string
	Step        string
	Plan        int
	Plans       int
	Corrections int
	Events      []ChainTraceEvent `json:"events"`
}

// ChainTraceEvent is one trace row: the transition's order and time, the phase
// and step before the event, the member whose round closed and its round, the
// decoded event and action, and the halt reason when there is one.
type ChainTraceEvent struct {
	Seq    int
	TS     time.Time
	Phase  string
	Step   string
	Member string
	Round  int
	Plan   int
	Event  chain.Event
	Action chain.Action
	Reason string
	// Flow and FlowAction are a workflow row's decoded event and action,
	// nil on a row the fixed state machine wrote.
	Flow       *workflow.Event
	FlowAction *workflow.Action
}

// ChainTrace reads one chain's state and its trace rows, in seq order. A
// stored event or action that does not decode is an error rather than a
// guess.
func ChainTrace(ctx context.Context, rt Runtime, name string) (ChainTraceDoc, error) {
	c, err := rt.Store.Chain(name)
	if err != nil {
		return ChainTraceDoc{}, err
	}
	if chain.OnServer(c) {
		return chainServerTrace(ctx, rt, c)
	}
	return chainStoredTrace(rt, c)
}

// chainStoredTrace is a chain's trace from the events this machine stored,
// in seq order, decoded exactly as a server view's rows are. It is the whole
// answer for a local chain, and the answer for a server chain the server has
// released.
func chainStoredTrace(rt Runtime, c db.ChainRow) (ChainTraceDoc, error) {
	rows, err := rt.Store.ChainEvents(c.Name)
	if err != nil {
		return ChainTraceDoc{}, err
	}

	doc := ChainTraceDoc{
		Name: c.Name, Status: c.Status, Phase: c.Phase, Step: c.Step,
		Plan: c.Plan, Plans: c.Plans, Corrections: c.Corrections,
	}
	// A converted chain carries both old and new rows, whose stopped and
	// needs_you kinds share a name: decode per row, preferring the workflow
	// vocabulary and falling back to the legacy one.
	for _, r := range rows {
		ev, err := chainTraceEvent(r.Seq, r.TS, r.Phase, r.Step, r.Member, r.Round, r.Plan, r.Event, r.Action, r.Reason)
		if err != nil {
			return ChainTraceDoc{}, fmt.Errorf("chain %s: %w", c.Name, err)
		}
		doc.Events = append(doc.Events, ev)
	}
	return doc, nil
}

// chainTraceEvent decodes one stored trace row into a ChainTraceEvent: the
// workflow vocabulary first, then the fixed state machine's legacy decode.
// A pre-conversion row keeps decoding as the legacy event it is.
func chainTraceEvent(seq int, ts time.Time, phase, step, member string, round, plan int, eventJSON, actionJSON, reason string) (ChainTraceEvent, error) {
	fev, ferr := workflow.DecodeEvent(eventJSON)
	if ferr == nil {
		if act, aerr := workflow.DecodeAction(actionJSON); aerr == nil {
			return ChainTraceEvent{
				Seq: seq, TS: ts, Step: step, Member: member, Round: round, Plan: plan,
				Reason: reason, Flow: &fev, FlowAction: &act,
			}, nil
		}
	}
	ev, everr := chain.DecodeEvent(eventJSON)
	act, aerr := chain.DecodeAction(actionJSON)
	if err := errors.Join(everr, aerr); err != nil {
		// A custom workflow's row can hold a move neither vocabulary has. It
		// shows under the word it was stored with, so the trace still reads.
		var fact workflow.Action
		if json.Unmarshal([]byte(eventJSON), &fev) != nil || json.Unmarshal([]byte(actionJSON), &fact) != nil {
			return ChainTraceEvent{}, err
		}
		return ChainTraceEvent{
			Seq: seq, TS: ts, Step: step, Member: member, Round: round, Plan: plan,
			Reason: reason, Flow: &fev, FlowAction: &fact,
		}, nil
	}
	return ChainTraceEvent{
		Seq: seq, TS: ts, Phase: phase, Step: step, Member: member, Round: round, Plan: plan,
		Event: ev, Action: act, Reason: reason,
	}, nil
}

// RenderTrace renders a trace document as one line per event, in seq order.
// A row written before the plan column existed (plan 0) falls back to the
// chain's current plan.
func RenderTrace(doc ChainTraceDoc) string {
	var b strings.Builder
	for _, e := range doc.Events {
		if e.Flow != nil && e.FlowAction != nil {
			b.WriteString(flowTraceLine(e))
			b.WriteByte('\n')
			continue
		}
		plan := e.Plan
		if plan == 0 {
			plan = doc.Plan
		}
		b.WriteString(chain.TraceLine{
			Plan: plan, Plans: doc.Plans,
			Phase: chain.Phase(e.Phase), Step: chain.Step(e.Step),
			Member: e.Member, Round: e.Round,
			Event: e.Event, Action: e.Action, Reason: e.Reason,
		}.Line())
		b.WriteByte('\n')
	}
	return b.String()
}

// flowTraceLine renders one workflow trace row: the step it was on, the round
// or check run, the outcomes it carried and the target it chose. A cleanup
// close renders its exit and duration, with a warning marker on a nonzero
// exit; a skipped placed cleanup renders the skip and its warning.
func flowTraceLine(e ChainTraceEvent) string {
	var b strings.Builder
	switch e.Flow.Kind {
	case workflow.EventCheckClosed:
		if e.Flow.Result == "done" {
			if e.Flow.Run == 0 && e.Flow.Log == "" {
				b.WriteString(e.Step + " skipped")
				if e.Flow.Reason != "" {
					b.WriteString(" (" + e.Flow.Reason + ")")
				}
			} else {
				duration := (time.Duration(e.Flow.DurationMS) * time.Millisecond).String()
				fmt.Fprintf(&b, "%s run %d exit=%d %s", e.Step, e.Flow.Run, e.Flow.ExitCode, duration)
				if e.Flow.ExitCode != 0 {
					b.WriteString(" warning: cleanup failed")
				} else if e.Flow.Reason != "" {
					b.WriteString(" (" + e.Flow.Reason + ")")
				}
			}
		} else {
			fmt.Fprintf(&b, "%s run %d", e.Step, e.Flow.Run)
			if e.Flow.Result != "" {
				b.WriteString("  result=" + e.Flow.Result)
			}
		}
	case workflow.EventStepClosed:
		fmt.Fprintf(&b, "%s r%d", e.Step, e.Round)
		if text := flowOutcomesText(e.Flow.Outcomes); text != "" {
			b.WriteString("  " + text)
		}
	case workflow.EventStopped:
		fmt.Fprintf(&b, "%s stopped", e.Step)
	case workflow.EventNeedsYou:
		fmt.Fprintf(&b, "%s needs you", e.Step)
	default:
		b.WriteString(e.Step)
		if e.Flow.Kind != "" {
			b.WriteString(" " + string(e.Flow.Kind))
		}
	}
	b.WriteString(" → " + flowTargetText(*e.FlowAction))
	if e.Flow.Kind == workflow.EventNeedsYou {
		if reason := manualTraceReason(e); reason != "" {
			b.WriteString(" (" + reason + ")")
		}
	}
	return b.String()
}

// manualTraceReason is the reviewed human round a resume's trace row names,
// empty when the row is not such a review: other needs-you rows keep no
// marker, so a re-send never reads as a manual review.
func manualTraceReason(e ChainTraceEvent) string {
	if strings.HasPrefix(e.Reason, "manual ") {
		return e.Reason
	}
	return ""
}

func flowOutcomesText(outcomes map[string]string) string {
	if len(outcomes) == 0 {
		return ""
	}
	keys := make([]string, 0, len(outcomes))
	for key := range outcomes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	pairs := make([]string, 0, len(keys))
	for _, key := range keys {
		pairs = append(pairs, key+"="+outcomes[key])
	}
	return strings.Join(pairs, ", ")
}

func flowTargetText(act workflow.Action) string {
	switch act.Kind {
	case workflow.ActionSend:
		if act.Step != "" {
			return act.Step
		}
		return "send " + act.Actor
	case workflow.ActionRunCheck:
		return act.Step
	case workflow.ActionFinish:
		return "done"
	case workflow.ActionHalt:
		return "halt"
	case workflow.ActionStop:
		return "stopped"
	default:
		return string(act.Kind)
	}
}

// showTrace answers `show <n> --trace`: the chain's state and its ordered
// trace. A name the store holds no chain for is refused, since only a chain
// has a trace.
func showTrace(ctx context.Context, rt Runtime, opts ShowOptions) (ShowResult, error) {
	if _, err := rt.Store.Chain(opts.Name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ShowResult{}, fmt.Errorf("show: %s: --trace: %w", opts.Name, ErrNotAChain)
		}
		return ShowResult{}, err
	}
	doc, err := ChainTrace(ctx, rt, opts.Name)
	if err != nil {
		return ShowResult{}, err
	}
	return ShowResult{
		Name:    opts.Name,
		Live:    true,
		Section: ShowTrace,
		Text:    RenderTrace(doc),
		Trace:   &doc,
	}, nil
}

// showWorkflow answers `show <n> --workflow`: the definition the chain took
// at start, printed as indented JSON. A name the store holds no workflow
// chain for is refused.
func showWorkflow(ctx context.Context, rt Runtime, opts ShowOptions) (ShowResult, error) {
	_ = ctx
	c, err := rt.Store.Chain(opts.Name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ShowResult{}, fmt.Errorf("show: %s: --workflow: %w", opts.Name, ErrNotAChain)
		}
		return ShowResult{}, err
	}
	if _, err := chain.WorkflowDef(c); err != nil {
		return ShowResult{}, err
	}
	// The stored text is printed and not what was read from it, so a part this
	// release does not know is still on the page.
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, c.WorkflowJSON, "", "  "); err != nil {
		return ShowResult{}, err
	}
	return ShowResult{
		Name:    opts.Name,
		Live:    true,
		Section: ShowWorkflow,
		Text:    pretty.String() + "\n",
	}, nil
}
