package relevo

import (
	"testing"

	"github.com/fuad-daoud/relevo/internal/workflow"
)

// sameMemberFlow gives both the writer and the reader two rounds in a row.
const sameMemberFlow = `{
  "name": "samemember",
  "inputs": {"plans": "required"},
  "start": "plans",
  "steps": {
    "plans": {"for-each": "plans", "on": {"next": "build", "empty": "done"}},
    "build": {"run": "builder", "seed": "{{plans.current}}", "on": {"done": "polish"}},
    "polish": {"run": "builder", "seed": "polish the build", "on": {"done": "review"}},
    "review": {"run": "assistant", "seed": "review the build", "on": {"verdict=pass": "again", "verdict=changes": {"halt": "changes"}}},
    "again": {"run": "assistant", "seed": "review it again", "on": {"verdict=pass": "done", "verdict=changes": {"halt": "changes"}}}
  }
}
`

// TestAMembersSecondRoundInARowStaysOnRecord: the close that starts it must not save the
// binding from before over it.
func TestAMembersSecondRoundInARowStaysOnRecord(t *testing.T) {
	t.Parallel()
	rt, _ := chainRuntime(t)
	fr := runnerOf(t, rt)
	startFlowChain(t, rt, sameMemberFlow)

	running := func(member string, round int) {
		t.Helper()
		last := fr.handles[len(fr.handles)-1]
		tickOnce(t, rt)
		b := chainBinding(t, rt, member)
		if handleOf(b.Builder) != last || b.Round != round || !b.RoundStartedAt.Equal(rt.Now()) {
			t.Errorf("%s names process %d in round %d, started at %s; want %d in round %d",
				member, b.Builder.PID, b.Round, b.RoundStartedAt, last.PID, round)
		}
		if len(fr.kills) != 0 {
			t.Errorf("killed %v, want every round to run on", fr.kills)
		}
	}
	chainBuilderClose(t, rt, "shop", chainDoneBody())
	running("shop", 2)
	chainBuilderClose(t, rt, "shop", chainDoneBody())
	const reader = "shop-assistant"
	running(reader, 1)
	chainReaderClose(t, rt, reader, chainVerdictBody("pass"))
	running(reader, 2)
	chainReaderClose(t, rt, reader, chainVerdictBody("pass"))
	if row := flowChainRow(t, rt); row.Status != string(workflow.StatusDone) || fr.started != 4 {
		t.Errorf("chain is %s (%q) after %d starts, want it done after 4", row.Status, row.Reason, fr.started)
	}
}
