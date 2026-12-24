package relevo

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/workflow"
)

// TestAResumeToAnotherStepEndsAFoundCheck: no close of the check is awaited any more, so
// it is not left to run beside the step, nor taken for the check of a later one.
func TestAResumeToAnotherStepEndsAFoundCheck(t *testing.T) {
	t.Parallel()
	c := dieInCheck(t, "after a round")
	c.tick(t, 2)
	c.halted(t)
	c.fr.findErr = nil
	c.clock.now = c.clock.now.Add(time.Minute)
	c.tick(t, 2)
	c.halted(t)
	found := c.fr.handles[len(c.fr.handles)-1]

	if _, err := ChainResume(context.Background(), c.rt, ResumeOptions{Name: "shop", From: "build"}); err != nil {
		t.Fatalf("ChainResume: %v", err)
	}
	if !slices.Contains(c.fr.kills, found) || c.fr.started != c.before+1 {
		t.Errorf("%d more starts, killed %v; want the found check %v ended and the build started", c.fr.started-c.before, c.fr.kills, found)
	}
	if row := loadChainCheck(t, c.rt, c.run); row.Result != chainCheckStopped {
		t.Errorf("the found run = %+v, want it stopped", row)
	}
	chainBuilderClose(t, c.rt, "shop", chainDoneBody())
	if run, _ := flowCheckRun(t, c.rt, "shop"); run != c.run+1 {
		t.Errorf("run %d is the build's check, want a new one", run)
	}
	c.green(t)
}

// TestAResumeToAnotherStepWaitsForAFoundRound: the round is work, so the human ends it,
// and the resume says how.
func TestAResumeToAnotherStepWaitsForAFoundRound(t *testing.T) {
	t.Parallel()
	for how, tc := range map[string]struct {
		from   string
		starts int
	}{
		"a reader":    {"build", 7},
		"the builder": {"review", 4},
	} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			d := memberDeaths[how]
			r := dieInMember(t, how)
			r.tick(t, 2)
			r.haltedForMember(t, how)
			r.fr.findErr = nil
			r.clock.Advance(time.Minute)
			r.tick(t, 2)
			r.haltedForMember(t, how)

			_, err := ChainResume(context.Background(), r.rt, ResumeOptions{Name: "shop", From: tc.from})
			var open *RoundOpenError
			if !errors.As(err, &open) || open.Member != d.member || open.Round != d.round || !strings.Contains(err.Error(), "relevo stop "+d.member) {
				t.Fatalf("ChainResume = %v, want it refused for round %d of %s", err, d.round, d.member)
			}
			r.haltedForMember(t, how)

			// The command is the chain's where the member has the chain's name.
			stop := func() error { return second(Stop(context.Background(), r.rt, d.member, StopOptions{})) }
			if d.member == "shop" {
				stop = func() error { return second(ChainStop(context.Background(), r.rt, "shop")) }
			}
			if err := stop(); err != nil {
				t.Fatalf("relevo stop %s: %v", d.member, err)
			}
			if _, err := ChainResume(context.Background(), r.rt, ResumeOptions{Name: "shop", From: tc.from}); err != nil {
				t.Fatalf("ChainResume after the stop: %v", err)
			}
			if row := flowChainRow(t, r.rt); row.Status != string(workflow.StatusRunning) {
				t.Errorf("chain is %s (%q), want it running", row.Status, row.Reason)
			}
			r.ends(t, tc.starts)
		})
	}
}
