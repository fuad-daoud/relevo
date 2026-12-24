package relevo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/reporttail"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/usage"
	relevoview "github.com/fuad-daoud/relevo/internal/view"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// chainPullRuntime is a chain runtime whose remote is the given fake and whose
// transport absorbs a bundle: what every pull test needs before it seeds a
// server chain.
func chainPullRuntime(t *testing.T, fr *fakeRemote) Runtime {
	t.Helper()
	rt, _ := chainRuntime(t)
	rt.Remote = fr
	rt.Transport = &fakeTransport{}
	return rt
}

// chainPullMember is one member view with the rounds it closed: the view's
// Round is one past closed, the way a closed round advances a binding, and
// every round carries the done outcome and a diff.
func chainPullMemberView(part, name string, closed int, shape string) remote.ChainMemberView {
	mv := remote.ChainMemberView{Part: part, Name: name}
	mv.View = remote.BindingView{
		Name: name, Round: closed + 1, ClosedRound: closed,
		RoundState: remote.RoundIdle, Shape: shape, State: string(store.StateActive),
	}
	for r := 1; r <= closed; r++ {
		mv.Rounds = append(mv.Rounds, remote.ClosedRoundView{
			Round: r, ReportOutcome: reporttail.OutcomeDone,
			DiffNote: "1 file changed", DiffCommits: 1, DiffTree: "clean",
		})
	}
	return mv
}

// chainPullView is a server view whose three members closed the given rounds.
// A non-zero builderClosed gives the builder a result commit, so its branch
// has something to absorb.
func chainPullView(name, status string, builderClosed, reviewerClosed, plannerClosed int) remote.ChainView {
	builder := chainPullMemberView(chain.MemberBuilder, name, builderClosed, store.ShapeWriter)
	if builderClosed > 0 {
		builder.View.ResultCommit = fmt.Sprintf("builder-commit-%d", builderClosed)
	}
	v := chainPullViewOf(name, status,
		builder,
		chainPullMemberView(chain.MemberReviewer, name+"-rev", reviewerClosed, store.ShapeReader),
		chainPullMemberView(chain.MemberPlanner, name+"-plan", plannerClosed, store.ShapeReader),
	)
	return v
}

// chainPullViewOf is chainPullView with the members named directly.
func chainPullViewOf(name, status string, members ...remote.ChainMemberView) remote.ChainView {
	return remote.ChainView{
		Name: name, Status: status,
		Phase: string(chain.PhaseBuild), Step: string(chain.StepBuilding),
		Plan: 1, Plans: 1,
		AwaitingMember: chain.MemberBuilder, AwaitingRound: 1,
		Base: seedRemoteBase, Branch: "relevo/" + name,
		Members: members,
	}
}

// chainPullFiles serves a closed round's writer files for any round.
func chainPullFiles() func(context.Context, string, string, int, string) (io.ReadCloser, error) {
	files := map[string]string{
		"plan":   "the round prompt\n",
		"report": chainDoneBody(),
		"diff":   "--- a/f\n+++ b/f\n",
		"log":    "builder log\n",
	}
	return func(_ context.Context, _, _ string, _ int, kind string) (io.ReadCloser, error) {
		if body, ok := files[kind]; ok {
			return io.NopCloser(strings.NewReader(body)), nil
		}
		return nil, &client.HTTPError{Status: 404, Body: remote.ErrorBody{Code: "not_found"}}
	}
}

// chainPullArtifactFuncs serve every reader round one output file, so a pulled
// reader round installs its artifact instead of asking for a human.
func chainPullArtifactFuncs() (func(context.Context, string, string, int) (remote.ArtifactList, error), func(context.Context, string, string, int, string) (io.ReadCloser, error)) {
	list := func(_ context.Context, _, _ string, _ int) (remote.ArtifactList, error) {
		return remote.ArtifactList{
			Actor: "reviewer", Output: "findings",
			Files: []remote.ArtifactFile{{Rel: "findings", Size: 12}},
		}, nil
	}
	body := func(_ context.Context, _, _ string, _ int, _ string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("review output\n")), nil
	}
	return list, body
}

// chainPullFake is the server the pull tests read: the given view and files.
func chainPullFake(view remote.ChainView) *fakeRemote {
	artifacts, artifact := chainPullArtifactFuncs()
	return &fakeRemote{
		getChainResp:       view,
		roundFileFunc:      chainPullFiles(),
		roundArtifactsFunc: artifacts,
		roundArtifactFunc:  artifact,
	}
}

// pullRounds runs one chain pull over the stored chain and returns the row.
func pullRounds(t *testing.T, rt Runtime, name string) {
	t.Helper()
	if err := chainPullServers(context.Background(), rt); err != nil {
		t.Fatalf("chainPullServers: %v", err)
	}
	_ = chainStoredRow(t, rt, name)
}

// TestChainPullInstallsEveryRoundInOrder pins the whole install: a builder
// three rounds ahead, a reviewer two and a planner one all arrive, in order,
// with their prompt files, their reports and a consumed entry each.
func TestChainPullInstallsEveryRoundInOrder(t *testing.T) {
	t.Parallel()

	fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 3, 2, 1))
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")

	pullRounds(t, rt, "shop")

	builder := chainBinding(t, rt, "shop")
	if builder.Round != 4 {
		t.Errorf("builder round = %d, want 4 after rounds 1-3", builder.Round)
	}
	if builder.Builder.LastKnown != "builder-commit-3" || builder.RoundClosedTree != "builder-commit-3" {
		t.Errorf("builder last known = %q closed tree = %q, want the newest result commit",
			builder.Builder.LastKnown, builder.RoundClosedTree)
	}
	if builder.State != store.StateActive {
		t.Errorf("builder state = %q, want active", builder.State)
	}

	for r := 1; r <= 3; r++ {
		if !HasPromptEntry(chainLog(t, rt, "shop"), r) {
			t.Errorf("builder round %d has no prompt entry", r)
		}
		if !HasEntry(chainLog(t, rt, "shop"), r, store.DirToMasterMind, store.KindReport) {
			t.Errorf("builder round %d has no report entry", r)
		}
		if _, err := rt.Store.ReadFile(rt.Store.ReportPath("shop", r)); err != nil {
			t.Errorf("builder round %d report file: %v", r, err)
		}
		if _, err := rt.Store.ReadFile(rt.Store.PromptPath("shop", r)); err != nil {
			t.Errorf("builder round %d prompt file: %v", r, err)
		}
	}

	rev := chainBinding(t, rt, "shop-rev")
	if rev.Round != 3 {
		t.Errorf("reviewer round = %d, want 3 after rounds 1-2", rev.Round)
	}
	if plan := chainBinding(t, rt, "shop-plan"); plan.Round != 2 {
		t.Errorf("planner round = %d, want 2 after round 1", plan.Round)
	}

	for _, e := range chainLog(t, rt, "shop") {
		if e.Kind == store.KindReport && !e.Confirmed {
			t.Errorf("report entry for round %d is not consumed: %+v", e.Round, e)
		}
		if e.Kind == store.KindReport && !strings.Contains(e.Note, "consumed by chain shop") {
			t.Errorf("report entry %q does not name the chain", e.Note)
		}
	}

	// The prompt entries carry the member's chain step note, exactly as a
	// staged round does.
	if !promptNoteFor(chainLog(t, rt, "shop"), 1, "chain builder") {
		t.Errorf("prompt entry = %+v, want the chain builder note", chainLog(t, rt, "shop"))
	}
}

// TestChainPullAbsorbsTheBuilderBranch pins the branch catch-up: one bundle is
// requested for the builder at the closed round and the last known commit, and
// no reader asks for one.
func TestChainPullAbsorbsTheBuilderBranch(t *testing.T) {
	t.Parallel()

	fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 2, 1, 0))
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")
	// A reader carries a result commit too, so a pull that fetched a bundle
	// for one is visible rather than accidentally skipped.
	view := fr.getChainResp
	for i := range view.Members {
		if view.Members[i].Part == chain.MemberReviewer {
			view.Members[i].View.ResultCommit = "reviewer-commit-1"
		}
	}
	fr.getChainResp = view
	b := chainBinding(t, rt, "shop")
	b.Builder.LastKnown = "builder-commit-0"
	if err := rt.Store.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}

	pullRounds(t, rt, "shop")

	if n := countCalls(fr, "RoundBundle:zen:shop:2:builder-commit-0"); n != 1 {
		t.Errorf("builder bundle calls = %d, want 1 at round 2 since the last known commit: %v", n, fr.calls)
	}
	if n := countCalls(fr, "RoundBundle:zen:shop-rev"); n != 0 {
		t.Errorf("reviewer bundle calls = %d, want none for a reader: %v", n, fr.calls)
	}
	after := chainBinding(t, rt, "shop")
	if after.Builder.LastKnown != "builder-commit-2" {
		t.Errorf("LastKnown = %q, want the absorbed result commit", after.Builder.LastKnown)
	}
}

// TestChainPullStopsAtAFailedRound pins the in-order rule: a round that cannot
// be fetched installs none after it, and the next pass resumes there.
func TestChainPullStopsAtAFailedRound(t *testing.T) {
	t.Parallel()

	base := chainPullFiles()
	fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 3, 0, 0))
	fr.roundFileFunc = func(ctx context.Context, server, name string, round int, kind string) (io.ReadCloser, error) {
		if round == 2 {
			return nil, errors.New("boom")
		}
		return base(ctx, server, name, round, kind)
	}
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")

	pullRounds(t, rt, "shop")

	builder := chainBinding(t, rt, "shop")
	if builder.Round != 2 {
		t.Fatalf("builder round = %d, want 2: only round 1 may install", builder.Round)
	}
	if !HasEntry(chainLog(t, rt, "shop"), 1, store.DirToMasterMind, store.KindReport) {
		t.Error("round 1 must be installed")
	}
	if HasEntry(chainLog(t, rt, "shop"), 2, store.DirToMasterMind, store.KindReport) {
		t.Error("round 2 must not be installed while its fetch fails")
	}

	// The server answers again: the next pass resumes at round 2.
	fr.roundFileFunc = chainPullFiles()
	pullRounds(t, rt, "shop")
	if builder := chainBinding(t, rt, "shop"); builder.Round != 4 {
		t.Errorf("builder round = %d, want 4 after the failed round clears", builder.Round)
	}
}

// TestChainPullSavesTheRoundsBeforeAFailedInstall pins the in-order save when a
// round's files cannot be installed: the rounds before it commit with the member
// advanced past them while the failed round does not, so the next pass resumes
// at that round instead of re-installing the earlier rounds and doubling their
// log entries.
func TestChainPullSavesTheRoundsBeforeAFailedInstall(t *testing.T) {
	t.Parallel()

	fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 2, 0, 0))
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")

	// Round 2's install fails: its report path is a directory, so the apply's
	// rename cannot land the fetched report there.
	if err := os.MkdirAll(rt.Store.ReportPath("shop", 2), 0o755); err != nil {
		t.Fatalf("occupy round 2's report path: %v", err)
	}

	pullRounds(t, rt, "shop")

	if b := chainBinding(t, rt, "shop"); b.Round != 2 {
		t.Fatalf("builder round = %d, want 2: round 1 lands and round 2 stops there", b.Round)
	}
	if got := countLogEntries(chainLog(t, rt, "shop"), 1, store.DirToBuilder, store.KindPrompt); got != 1 {
		t.Fatalf("round 1 prompt entries = %d, want 1", got)
	}
	if got := countLogEntries(chainLog(t, rt, "shop"), 1, store.DirToMasterMind, store.KindReport); got != 1 {
		t.Fatalf("round 1 report entries = %d, want 1", got)
	}

	// The second pass resumes at round 2 and must not revisit round 1.
	pullRounds(t, rt, "shop")

	if got := countLogEntries(chainLog(t, rt, "shop"), 1, store.DirToBuilder, store.KindPrompt); got != 1 {
		t.Errorf("after a second pass, round 1 prompt entries = %d, want still 1", got)
	}
	if got := countLogEntries(chainLog(t, rt, "shop"), 1, store.DirToMasterMind, store.KindReport); got != 1 {
		t.Errorf("after a second pass, round 1 report entries = %d, want still 1", got)
	}
}

// TestChainPullInstallsEachRoundsOwnFacts pins the per-round facts a chain pull
// copies: a member that closed two rounds, one unmarked with a switch, prior
// tokens and clean work of its own and one marked with a different switch, other
// prior tokens and uncommitted work, installs each round with its own facts. A
// pull that installed both rounds from the newest round's facts would read the
// older round as marked, name a switch it never took, bill it for the newer
// round's tokens, and tell it has uncommitted work it never left.
//
// Mutation: drop PriorTokens or DirtyCommit from the copy in chainRoundView and
// round 1 records round 2's figures.
func TestChainPullInstallsEachRoundsOwnFacts(t *testing.T) {
	t.Parallel()

	const (
		firstNote  = "unmarked"
		secondNote = "gate=fail"
		firstSw    = "switched builder (rate-limited: 429): picked agy/test/m for builder: order #2"
		secondSw   = "switched builder (exited (code 1) without a report): picked claude/test/m for builder: order #5"
	)
	firstPrior := usage.Tokens{In: 111, Out: 11}
	secondPrior := usage.Tokens{In: 222, Out: 22}
	view := chainPullView("shop", string(chain.StatusRunning), 2, 0, 0)
	builder := &view.Members[0]
	builder.Rounds[0].ReportNote = firstNote
	builder.Rounds[0].Switches = []string{firstSw}
	builder.Rounds[0].PriorTokens = &firstPrior
	builder.Rounds[1].ReportNote = secondNote
	builder.Rounds[1].Switches = []string{secondSw}
	builder.Rounds[1].PriorTokens = &secondPrior
	builder.Rounds[1].DirtyCommit = "dirty-commit-2"
	fr := chainPullFake(view)
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")

	pullRounds(t, rt, "shop")

	entries := chainLog(t, rt, "shop")
	for _, c := range []struct {
		round   int
		note    string
		switch_ string
		prior   usage.Tokens
		dirty   bool
	}{
		{1, firstNote, firstSw, firstPrior, false},
		{2, secondNote, secondSw, secondPrior, true},
	} {
		e, ok := lastReportEntry(entries, c.round)
		if !ok {
			t.Fatalf("no report entry for round %d: %+v", c.round, entries)
		}
		if !strings.Contains(e.Note, c.note) {
			t.Errorf("round %d report note = %q, want it to carry %q", c.round, e.Note, c.note)
		}
		if lines := switchPayloadLines(e.Payload); len(lines) != 1 || lines[0] != "Switch: "+c.switch_ {
			t.Errorf("round %d switch lines = %q, want only its own %q", c.round, lines, c.switch_)
		}
		if e.PriorTokens == nil {
			t.Errorf("round %d report entry PriorTokens = nil, want %+v", c.round, c.prior)
		} else if *e.PriorTokens != c.prior {
			t.Errorf("round %d report entry PriorTokens = %+v, want %+v", c.round, *e.PriorTokens, c.prior)
		}
		dirty := fmt.Sprintf("uncommitted work at refs/relevo/shop/round-%d", c.round)
		if got := strings.Contains(e.Note, dirty); got != c.dirty {
			t.Errorf("round %d report note = %q, want the uncommitted-work clause: %v", c.round, e.Note, c.dirty)
		}
	}
}

// TestChainPullInstallsTheNewestRoundFromTheMemberView pins the fallback a
// server older than the uncommitted-work and prior-tokens fields needs: it
// carries both on the member view and sends neither in the round it lists. The
// newest round installs with the two figures that view holds, and an older one
// installs clean -- the server keeps no older figures, so a fallback that
// reached past the newest round would read the newest round's values as an
// older round's own.
//
// Mutation: drop the chainRoundFacts call (or the fallback inside it) from
// chainRoundView and the newest round installs as clean and unbilled.
func TestChainPullInstallsTheNewestRoundFromTheMemberView(t *testing.T) {
	t.Parallel()

	newestPrior := usage.Tokens{In: 222, Out: 22}
	view := chainPullView("shop", string(chain.StatusRunning), 2, 0, 0)
	builder := &view.Members[0]
	builder.View.DirtyCommit = "dirty-commit-2"
	builder.View.PriorTokens = &newestPrior
	// Neither round entry carries the two fields, the way a server that
	// predates them answers: the round list is empty of both.
	fr := chainPullFake(view)
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")

	pullRounds(t, rt, "shop")

	entries := chainLog(t, rt, "shop")
	for _, c := range []struct {
		round int
		prior *usage.Tokens
	}{
		{1, nil},
		{2, &newestPrior},
	} {
		e, ok := lastReportEntry(entries, c.round)
		if !ok {
			t.Fatalf("no report entry for round %d: %+v", c.round, entries)
		}
		if c.prior == nil {
			if e.PriorTokens != nil {
				t.Errorf("round %d report entry PriorTokens = %+v, want nil: an older round has no figures to fall back to", c.round, *e.PriorTokens)
			}
		} else if e.PriorTokens == nil {
			t.Errorf("round %d report entry PriorTokens = nil, want %+v", c.round, *c.prior)
		} else if *e.PriorTokens != *c.prior {
			t.Errorf("round %d report entry PriorTokens = %+v, want %+v", c.round, *e.PriorTokens, *c.prior)
		}
		dirty := fmt.Sprintf("uncommitted work at refs/relevo/shop/round-%d", c.round)
		if got := strings.Contains(e.Note, dirty); got != (c.prior != nil) {
			t.Errorf("round %d report note = %q, want the uncommitted-work clause: %v", c.round, e.Note, c.prior != nil)
		}
	}
}

// countLogEntries counts a binding's entries of one shape for one round.
func countLogEntries(entries []store.LogEntry, round int, dir store.Direction, kind store.Kind) int {
	n := 0
	for _, e := range entries {
		if e.Round == round && e.Direction == dir && e.Kind == kind {
			n++
		}
	}
	return n
}

// TestChainPullQueuesTheEndDeliveryOnlyOnceCaughtUp pins the delivery's edge in
// arms: a server-stopped chain settles even while a member is behind, a caught
// up one queues exactly one, a second pass adds none, a resume that ends again
// queues one more, a resumed mirror whose member still cannot fetch re-arms to
// running, and a halted view keeps the caught-up rule.
func TestChainPullQueuesTheEndDeliveryOnlyOnceCaughtUp(t *testing.T) {
	t.Parallel()

	t.Run("server-stopped behind settles with one delivery", func(t *testing.T) {
		t.Parallel()

		// The builder's round files cannot be fetched, so it stays at the
		// seeded round while the server closed two: the mirror settles to
		// stopped anyway, with exactly one end delivery. The reviewer's
		// closed round is installable and lands while the builder is
		// behind, and the rounds the builder missed install on the later
		// pass whose files come back, without a second delivery.
		fr := chainPullFake(chainPullView("shop", string(chain.StatusStopped), 2, 1, 0))
		base := chainPullFiles()
		fr.roundFileFunc = chainPullRoundFilesFail("shop", base)
		rt := chainPullRuntime(t, fr)
		seedServerChain(t, rt, "shop")

		pullRounds(t, rt, "shop")

		if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusStopped) {
			t.Errorf("mirror status = %q, want stopped even with a member behind", row.Status)
		}
		if pending := chainPendingChain(t, rt, "shop"); len(pending) != 1 {
			t.Fatalf("pending deliveries = %d, want 1 while the builder is behind", len(pending))
		}
		if got := chainBinding(t, rt, "shop-rev"); got.Round != 2 {
			t.Errorf("reviewer round = %d, want 2: the installable round lands while a member is behind", got.Round)
		}
		if got := chainBinding(t, rt, "shop"); got.Round != 1 {
			t.Errorf("builder round = %d, want 1 while its fetch fails", got.Round)
		}

		// The builder's files come back: the rounds it missed install on
		// the later pass, and the end delivery never doubles.
		fr.roundFileFunc = base
		pullRounds(t, rt, "shop")

		if got := chainBinding(t, rt, "shop"); got.Round != 3 {
			t.Errorf("builder round = %d, want 3 after the rounds it missed install", got.Round)
		}
		if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusStopped) {
			t.Errorf("mirror status = %q, want still stopped after the builder caught up", row.Status)
		}
		if pending := chainPendingChain(t, rt, "shop"); len(pending) != 1 {
			t.Errorf("pending deliveries after the builder caught up = %d, want still 1", len(pending))
		}
	})

	t.Run("caught up queues one then a second pass adds none", func(t *testing.T) {
		t.Parallel()

		fr := chainPullFake(chainPullView("shop", string(chain.StatusStopped), 2, 1, 0))
		rt := chainPullRuntime(t, fr)
		seedServerChain(t, rt, "shop")

		pullRounds(t, rt, "shop")

		if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusStopped) {
			t.Fatalf("mirror status = %q, want stopped once caught up", row.Status)
		}
		if pending := chainPendingChain(t, rt, "shop"); len(pending) != 1 {
			t.Fatalf("pending deliveries = %d, want 1", len(pending))
		}
		if !strings.Contains(chainPendingChain(t, rt, "shop")[0].Payload, "chain shop stopped") {
			t.Errorf("payload = %q, want the chain end payload", chainPendingChain(t, rt, "shop")[0].Payload)
		}

		pullRounds(t, rt, "shop")
		if pending := chainPendingChain(t, rt, "shop"); len(pending) != 1 {
			t.Errorf("pending deliveries after a second pass = %d, want still 1", len(pending))
		}
	})

	t.Run("resumed then terminal again queues another", func(t *testing.T) {
		t.Parallel()

		view := chainPullView("shop", string(chain.StatusStopped), 1, 0, 0)
		fr := chainPullFake(view)
		rt := chainPullRuntime(t, fr)
		seedServerChain(t, rt, "shop")

		pullRounds(t, rt, "shop")
		if pending := chainPendingChain(t, rt, "shop"); len(pending) != 1 {
			t.Fatalf("pending deliveries = %d, want 1", len(pending))
		}

		// The server resumes, then ends again.
		view.Status = string(chain.StatusRunning)
		fr.getChainResp = view
		pullRounds(t, rt, "shop")
		if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusRunning) {
			t.Fatalf("mirror status = %q, want running again after a resume", row.Status)
		}

		view.Status = string(chain.StatusHalted)
		view.Reason = "reviewer gave no verdict"
		fr.getChainResp = view
		pullRounds(t, rt, "shop")

		if pending := chainPendingChain(t, rt, "shop"); len(pending) != 2 {
			t.Errorf("pending deliveries = %d, want a second after the resumed chain ended: %+v", len(pending), pending)
		}
	})

	t.Run("a member level with its closed round settles with one delivery", func(t *testing.T) {
		t.Parallel()

		// The builder's round files cannot be fetched, so it stays at round 1
		// while the server closed round 1: exactly level, not past it. The
		// reviewer installs normally and is caught up. A stopped view
		// settles the mirror anyway, and nothing doubles on the next pass.
		fr := chainPullFake(chainPullView("shop", string(chain.StatusStopped), 1, 1, 0))
		base := chainPullFiles()
		fr.roundFileFunc = chainPullRoundFilesFail("shop", base)
		rt := chainPullRuntime(t, fr)
		seedServerChain(t, rt, "shop")

		pullRounds(t, rt, "shop")

		if b := chainBinding(t, rt, "shop"); b.Round != 1 {
			t.Fatalf("builder round = %d, want 1: the fetch failed, so the round cannot advance", b.Round)
		}
		if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusStopped) {
			t.Errorf("mirror status = %q, want stopped: a server-stopped chain settles even with a member level with its closed round", row.Status)
		}
		if pending := chainPendingChain(t, rt, "shop"); len(pending) != 1 {
			t.Errorf("pending deliveries = %d, want the one end delivery", len(pending))
		}

		// The builder's files come back: the round it missed installs on the
		// next pass and the delivery stays at one.
		fr.roundFileFunc = base
		pullRounds(t, rt, "shop")

		if b := chainBinding(t, rt, "shop"); b.Round != 2 {
			t.Errorf("builder round = %d, want 2 once its files come back", b.Round)
		}
		if pending := chainPendingChain(t, rt, "shop"); len(pending) != 1 {
			t.Errorf("pending deliveries after the builder caught up = %d, want still 1", len(pending))
		}
	})

	t.Run("resumed while still behind returns to running", func(t *testing.T) {
		t.Parallel()

		// A stopped view settles the mirror first pass; a running view
		// re-arms it even while the member still cannot fetch its round, so
		// the mirror goes on pulling until the server ends it again.
		view := chainPullView("shop", string(chain.StatusStopped), 1, 1, 0)
		fr := chainPullFake(view)
		rounds := chainPullFiles()
		fr.roundFileFunc = chainPullRoundFilesFail("shop", rounds)
		rt := chainPullRuntime(t, fr)
		seedServerChain(t, rt, "shop")

		pullRounds(t, rt, "shop")
		if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusStopped) {
			t.Fatalf("mirror status = %q, want stopped after the settle", row.Status)
		}
		if pending := chainPendingChain(t, rt, "shop"); len(pending) != 1 {
			t.Fatalf("pending deliveries = %d, want 1", len(pending))
		}

		// The server resumes while the builder is still stuck.
		view.Status = string(chain.StatusRunning)
		fr.getChainResp = view
		pullRounds(t, rt, "shop")

		if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusRunning) {
			t.Errorf("mirror status = %q, want running again: a resume re-arms the mirror even with a member behind", row.Status)
		}
		if b := chainBinding(t, rt, "shop"); b.Round != 1 {
			t.Errorf("builder round = %d, want 1: the fetch still fails", b.Round)
		}
		if pending := chainPendingChain(t, rt, "shop"); len(pending) != 1 {
			t.Errorf("pending deliveries = %d, want still 1: the re-arm queues nothing", len(pending))
		}
	})
}

// TestChainPullCreatesAMemberTheServerAdded pins the late member: a server
// member the mirror does not name yet gets its binding created and its column
// written, so the same pass can install that member's rounds.
func TestChainPullCreatesAMemberTheServerAdded(t *testing.T) {
	t.Parallel()

	fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 1, 0, 0))
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")

	// The server's view carries the security member a resume added.
	view := fr.getChainResp
	view.Members = append(view.Members, chainPullMemberView(chain.MemberSecurity, "shop-sec", 1, store.ShapeReader))
	fr.getChainResp = view

	pullRounds(t, rt, "shop")

	sec, err := rt.Store.Load("shop-sec")
	if err != nil {
		t.Fatalf("the added member must exist: %v", err)
	}
	if !sec.Builder.Remote() || sec.Builder.Server != "zen" || sec.Shape != store.ShapeReader || sec.Branch != "" {
		t.Errorf("security member = %+v, want a branchless reader remote on zen", sec)
	}
	if row := chainStoredRow(t, rt, "shop"); row.Security != "shop-sec" {
		t.Errorf("row security = %q, want shop-sec", row.Security)
	}
	if !HasEntry(chainLog(t, rt, "shop-sec"), 1, store.DirToMasterMind, store.KindReport) {
		t.Error("the added member's closed round must be installed in the same pass")
	}
}

// TestAnAddedMemberIsTheOneTheServerKeepsRoundsFor pins that a member a resume added on
// the server gets the id its rounds are kept for, so they are collected also after a
// person took it off the list. An id that something here has already, or that is none, is
// not taken from the server.
func TestAnAddedMemberIsTheOneTheServerKeepsRoundsFor(t *testing.T) {
	t.Parallel()
	const kept = "01SENTWITHTHERESUME"
	for name, c := range map[string]struct {
		id    func(rt Runtime) string
		taken bool
	}{
		"the sent one":    {func(Runtime) string { return kept }, true},
		"none":            {func(Runtime) string { return "" }, false},
		"no id":           {func(Runtime) string { return "../shop" }, false},
		"another binding": {func(rt Runtime) string { return mustID(t, rt, "shop") }, false},
	} {
		fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 1, 0, 0))
		rt := chainPullRuntime(t, fr)
		seedServerChain(t, rt, "shop")
		sent := c.id(rt)
		sec := chainPullMemberView(chain.MemberSecurity, "shop-sec", 1, store.ShapeReader)
		sec.ClientBindingID, sec.View.ID = sent, "01ONTHESERVER"
		fr.getChainResp.Members = append(fr.getChainResp.Members, sec)
		pullRounds(t, rt, "shop")
		id := mustID(t, rt, "shop-sec")
		if (id == sent) != c.taken || id == mustID(t, rt, "shop") {
			t.Errorf("%s: the member is %q, the server keeps its rounds for %q", name, id, sent)
		}
		if !c.taken {
			continue
		}
		if _, err := rt.Store.Archive("shop-sec"); err != nil {
			t.Fatal(err)
		}
		own, err := roundCollector{rt: rt, server: "zen"}.ownCopy(remote.UnconfirmedRound{
			Binding: "01ONTHESERVER", Name: "shop-sec", Round: 1, ClientBindingID: sent,
		})
		if err != nil || own.RecordID != sent {
			t.Errorf("the collector finds %+v, %v for the removed member", own, err)
		}
	}
}

func mustID(t *testing.T, rt Runtime, name string) string {
	t.Helper()
	id, err := rt.Store.RecordID(name)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestChainPullAddedMemberGetsAMemberRow pins the chain_member write for a late
// member: a server member the mirror creates gets its chain_member row beside
// its binding, so view.ReadMembers and view.EndMembers include it.
func TestChainPullAddedMemberGetsAMemberRow(t *testing.T) {
	t.Parallel()

	fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 1, 0, 0))
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")

	view := fr.getChainResp
	sec := chainPullMemberView(chain.MemberSecurity, "shop-sec", 1, store.ShapeReader)
	sec.Actor = "security"
	view.Members = append(view.Members, sec)
	fr.getChainResp = view

	pullRounds(t, rt, "shop")

	rows, err := rt.Store.ChainMembers("shop")
	if err != nil {
		t.Fatalf("ChainMembers: %v", err)
	}
	found := false
	for _, m := range rows {
		if m.Binding == "shop-sec" {
			found = true
			if m.Actor != "security" {
				t.Errorf("member row actor = %q, want security", m.Actor)
			}
		}
	}
	if !found {
		t.Fatalf("chain_member rows = %+v, want shop-sec", rows)
	}

	row := chainStoredRow(t, rt, "shop")
	if got := relevoview.ReadMembers(rt.Store, row); !slices.Contains(got, "shop-sec") {
		t.Errorf("view.ReadMembers = %v, want shop-sec", got)
	}
	if got := relevoview.EndMembers(rt.Store, row); !slices.Contains(got, "shop-sec") {
		t.Errorf("view.EndMembers = %v, want shop-sec", got)
	}
}

// TestChainPullHaltsAChainGoneFromTheServer pins the missing chain: the mirror
// halts once with the server's absence as the reason, queues the one delivery,
// and a repeated 404 adds nothing.
func TestChainPullHaltsAChainGoneFromTheServer(t *testing.T) {
	t.Parallel()

	fr := &fakeRemote{
		getChainErr: &client.HTTPError{Status: 404, Body: remote.ErrorBody{Code: remote.CodeNotFound}},
	}
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")

	pullRounds(t, rt, "shop")

	row := chainStoredRow(t, rt, "shop")
	if row.Status != string(chain.StatusHalted) {
		t.Fatalf("mirror status = %q, want halted", row.Status)
	}
	if row.Reason != "chain shop is gone from zen" {
		t.Errorf("reason = %q, want it to name the chain and the server", row.Reason)
	}
	if pending := chainPendingChain(t, rt, "shop"); len(pending) != 1 {
		t.Fatalf("pending deliveries = %d, want 1", len(pending))
	}

	pullRounds(t, rt, "shop")
	if pending := chainPendingChain(t, rt, "shop"); len(pending) != 1 {
		t.Errorf("pending deliveries after a second 404 = %d, want still 1", len(pending))
	}
}

// TestChainPullDoesNotGetAGoneMirrorAgain pins the walk's gone filter: once a
// 404 halts the mirror with the gone reason, the next pass does not read the
// server for it, the same way a done mirror is never read again.
func TestChainPullDoesNotGetAGoneMirrorAgain(t *testing.T) {
	t.Parallel()

	fr := &fakeRemote{
		getChainErr: &client.HTTPError{Status: 404, Body: remote.ErrorBody{Code: remote.CodeNotFound}},
	}
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")

	pullRounds(t, rt, "shop")
	if n := countCalls(fr, "GetChain:zen:shop"); n != 1 {
		t.Fatalf("GetChain calls after the first pass = %d, want 1", n)
	}

	pullRounds(t, rt, "shop")
	if n := countCalls(fr, "GetChain:zen:shop"); n != 1 {
		t.Errorf("GetChain calls after a second pass = %d, want still 1: a gone mirror is not read again", n)
	}
}

// TestChainPullStopsPollingAHaltedMirrorOnceTheServerDropsIt pins the already
// halted mirror whose server chain later disappears. The chain halted the
// mirror with its own reason, so the gone wording is not yet on the row and
// the walk still reads it; the 404 stamps the gone reason over that reason and
// queues no end delivery, because the chain already ended once. From then the
// row reads as a gone mirror, so the walk stops reading the server for it.
func TestChainPullStopsPollingAHaltedMirrorOnceTheServerDropsIt(t *testing.T) {
	t.Parallel()

	fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 1, 0, 0))
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")

	// The server reports the chain halted with its own reason: the row takes
	// the chain's word, which is not the gone wording.
	view := fr.getChainResp
	view.Status = string(chain.StatusHalted)
	view.Reason = "builder halted on plan 8: the gate never ran"
	fr.getChainResp = view
	pullRounds(t, rt, "shop")

	row := chainStoredRow(t, rt, "shop")
	if row.Status != string(chain.StatusHalted) {
		t.Fatalf("mirror status = %q, want halted from the server's view", row.Status)
	}
	if row.Reason != view.Reason {
		t.Fatalf("reason = %q, want the chain's own halt reason %q", row.Reason, view.Reason)
	}
	if row.Reason == chain.GoneReason("shop", "zen") {
		t.Fatalf("reason = %q, want it not the gone wording", row.Reason)
	}
	before := len(chainPendingChain(t, rt, "shop"))

	// The server drops the chain. The 404 stamps the gone reason onto the
	// already halted row and queues no second end delivery.
	fr.getChainErr = &client.HTTPError{Status: 404, Body: remote.ErrorBody{Code: remote.CodeNotFound}}
	pullRounds(t, rt, "shop")

	row = chainStoredRow(t, rt, "shop")
	if row.Status != string(chain.StatusHalted) {
		t.Errorf("mirror status = %q, want still halted", row.Status)
	}
	if row.Reason != chain.GoneReason("shop", "zen") {
		t.Errorf("reason = %q, want the gone wording", row.Reason)
	}
	if after := len(chainPendingChain(t, rt, "shop")); after != before {
		t.Errorf("pending deliveries = %d, want %d: an already halted chain queues none more", after, before)
	}

	// The gone reason makes the walk skip the row, so the next pass reads the
	// server no further.
	before = countCalls(fr, "GetChain:zen:shop")
	pullRounds(t, rt, "shop")
	if n := countCalls(fr, "GetChain:zen:shop"); n != before {
		t.Errorf("GetChain calls = %d, want still %d: a gone mirror is not read again", n, before)
	}
}

// TestChainPullSkipsADoneMirror pins the walk's filter: a mirror the local
// machine has finished is never read from the server again.
func TestChainPullSkipsADoneMirror(t *testing.T) {
	t.Parallel()

	fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 1, 0, 0))
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		row, err := tx.Chain("shop")
		if err != nil {
			return err
		}
		row.Status = string(chain.StatusDone)
		return tx.ChainPut(row)
	}); err != nil {
		t.Fatalf("mark done: %v", err)
	}

	pullRounds(t, rt, "shop")

	if n := countCalls(fr, "GetChain:"); n != 0 {
		t.Errorf("GetChain calls = %d, want none for a done mirror", n)
	}
}

// TestServerChainMemberIsNotCollectedByThePerBindingPath pins the collect half
// of the split: a member's closed view is observed (its status word written)
// but nothing is installed -- no round advance, no prompt or report entry, no
// report file and no delivery. Only the chain pull collects it.
func TestServerChainMemberIsNotCollectedByThePerBindingPath(t *testing.T) {
	t.Parallel()

	fr := &fakeRemote{
		getBindingResp: remote.BindingView{
			Name: "shop", Round: 1, RoundState: remote.RoundClosed, ClosedRound: 1,
			ResultCommit: "builder-commit-1",
		},
		roundFileFunc: chainPullFiles(),
	}
	rt := chainPullRuntime(t, fr)
	b := seedServerChain(t, rt, "shop")

	pre := NewDaemon(rt, time.Minute).prefetchRemote(context.Background(), b, 0)
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		next, rerr := reconcileRemote(context.Background(), rt, tx, b, pre)
		if rerr != nil {
			return rerr
		}
		return tx.Save(next)
	}); err != nil {
		t.Fatalf("reconcileRemote on a member: %v", err)
	}
	if _, err := SyncRemote(context.Background(), rt); err != nil {
		t.Fatalf("SyncRemote: %v", err)
	}

	if got := chainBinding(t, rt, "shop").Round; got != b.Round {
		t.Errorf("member Round = %d, want %d unchanged", got, b.Round)
	}
	entries := chainLog(t, rt, "shop")
	if HasEntry(entries, 1, store.DirToMasterMind, store.KindReport) {
		t.Errorf("report entry installed for a member's closed round")
	}
	if HasPromptEntry(entries, 1) {
		t.Errorf("prompt entry staged for a member's closed round")
	}
	if _, err := rt.Store.ReadFile(rt.Store.ReportPath("shop", 1)); err == nil {
		t.Errorf("report file written for a member's closed round")
	}
	for _, c := range fr.calls {
		if strings.HasPrefix(c, "RoundFile:") {
			t.Errorf("calls = %v, want no round file fetched for a member", fr.calls)
		}
	}
	if pending := chainPendingChain(t, rt, "shop"); len(pending) != 0 {
		t.Errorf("pending deliveries = %d, want none", len(pending))
	}
}

// TestChainPullSetsStateFromView pins the mirror's engine state: the pull
// stores the shipped default and the engine state the server's legacy columns
// describe, through workflow.FromLegacy, so the mirror's read surfaces see the
// position the server drove.
func TestChainPullSetsStateFromView(t *testing.T) {
	t.Parallel()

	fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 0, 0, 0))
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")

	view := fr.getChainResp
	view.Phase = string(chain.PhaseBuild)
	view.Step = string(chain.StepReviewing)
	view.Plan, view.Plans, view.Corrections = 2, 2, 1
	view.AwaitingMember = chain.MemberReviewer
	view.AwaitingRound = 2
	fr.getChainResp = view

	pullRounds(t, rt, "shop")

	row := chainStoredRow(t, rt, "shop")
	if len(row.WorkflowJSON) == 0 || len(row.StateJSON) == 0 {
		t.Fatalf("mirror row carries workflow %d state %d bytes, want both", len(row.WorkflowJSON), len(row.StateJSON))
	}
	def, err := workflow.Parse(row.WorkflowJSON)
	if err != nil {
		t.Fatalf("parse the stored workflow: %v", err)
	}
	if def.Name != workflow.Default().Name {
		t.Errorf("stored workflow name = %q, want the shipped default", def.Name)
	}
	var st workflow.State
	if err := json.Unmarshal(row.StateJSON, &st); err != nil {
		t.Fatalf("decode the stored state: %v", err)
	}
	if st.At != "review" || st.Iter["plans"].Index != 1 {
		t.Errorf("state = at %q plan index %d, want review and 1", st.At, st.Iter["plans"].Index)
	}
}

// TestChainPullSkipsAChainWhoseServerIsNotConfigured pins the pull filter: a
// chain on a server the config no longer names is not pulled, while a chain
// on a configured server still is.
func TestChainPullSkipsAChainWhoseServerIsNotConfigured(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 0, 0, 0))
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")
	rt.Config = auditStore(t)
	seedServers := func(t *testing.T, servers remote.Servers) {
		t.Helper()
		body, err := client.EncodeServers(servers)
		if err != nil {
			t.Fatalf("EncodeServers: %v", err)
		}
		if _, err := rt.Config.As("test", "seed servers").Put(config.Servers, body); err != nil {
			t.Fatalf("Put servers: %v", err)
		}
	}

	seedServers(t, remote.Servers{"contabo": {URL: "https://contabo:7777", Fingerprint: "sha256:00"}})
	if err := chainPullServers(ctx, rt); err != nil {
		t.Fatalf("chainPullServers: %v", err)
	}
	if n := countCalls(fr, "GetChain:zen:shop"); n != 0 {
		t.Errorf("GetChain calls = %d, want none while zen is unconfigured: %v", n, fr.calls)
	}
	if row := chainStoredRow(t, rt, "shop"); row.Status != string(chain.StatusRunning) {
		t.Errorf("row status = %q, want running", row.Status)
	}

	fr.calls = nil
	seedServers(t, remote.Servers{
		"contabo": {URL: "https://contabo:7777", Fingerprint: "sha256:00"},
		"zen":     {URL: "https://zen:7777", Fingerprint: "sha256:00"},
	})
	if err := chainPullServers(ctx, rt); err != nil {
		t.Fatalf("chainPullServers: %v", err)
	}
	if n := countCalls(fr, "GetChain:zen:shop"); n != 1 {
		t.Errorf("GetChain calls = %d, want 1 once zen is configured: %v", n, fr.calls)
	}
}

// TestChainPullFailsWhenConfiguredServersCannotLoad pins the Load-error
// branch: a servers document no validated write could have produced still
// fails the pull before any server is contacted. The bad body is planted
// under the store with a raw write, bypassing the validating Put.
func TestChainPullFailsWhenConfiguredServersCannotLoad(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 0, 0, 0))
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")

	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "01MACHINE"})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	rt.Config = config.Open(d)
	t.Cleanup(func() { _ = d.Close() })
	if err := d.Tx(func(tx *db.Tx) error {
		return tx.SettingPut(db.Setting{Key: "servers/zen", Value: []byte("{not json")})
	}); err != nil {
		t.Fatalf("SettingPut: %v", err)
	}

	err = chainPullServers(ctx, rt)
	if err == nil || !strings.Contains(err.Error(), "chain pull configured servers") {
		t.Fatalf("chainPullServers err = %v, want the configured-servers load failure", err)
	}
	if n := countCalls(fr, "GetChain:zen:shop"); n != 0 {
		t.Errorf("GetChain calls = %d, want none before the config loads: %v", n, fr.calls)
	}
}

var _ = time.Second
