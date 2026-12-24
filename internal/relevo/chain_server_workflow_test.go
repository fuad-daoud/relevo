package relevo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// TestServerWithoutChainSettingsIsRefused pins that a server which would run a
// chain with its own config gets none, neither started nor resumed, and that the
// one sentence says which side to upgrade.
func TestServerWithoutChainSettingsIsRefused(t *testing.T) {
	t.Parallel()

	const want = "server zen does not take a chain's settings; upgrade relevo on server zen"
	refused := func(t *testing.T, fr *fakeRemote, err error) {
		t.Helper()
		if err == nil || err.Error() != want || !errors.Is(err, refusal.ErrRefused) {
			t.Errorf("err = %v, want the refusal %q", err, want)
		}
		for _, c := range fr.calls {
			if !strings.HasPrefix(c, "WhoAmI") {
				t.Errorf("calls = %v, want only WhoAmI", fr.calls)
			}
		}
	}
	for _, name := range []string{"default", "direct-fix"} {
		fr := chainServerFake()
		fr.noChainSettings = true
		rt, fg, _ := chainServerRuntime(t, fr)
		opts := chainServerOpts(t)
		opts.Workflow = name
		_, err := ChainStart(context.Background(), rt, opts)
		refused(t, fr, err)
		assertNothingCreated(t, rt, fg, "shop")
	}

	fr := chainServerFake()
	fr.noChainSettings = true
	rt, _, _ := chainServerRuntime(t, fr)
	seedServerChain(t, rt, "shop")
	_, err := ChainResume(context.Background(), rt, ResumeOptions{Name: "shop"})
	refused(t, fr, err)
}

// TestServerChainPostsDirectFix pins that a direct-fix chain is posted as itself,
// never as the default.
func TestServerChainPostsDirectFix(t *testing.T) {
	t.Parallel()

	fr := chainServerFake()
	fr.whoAmIResp.Features = append(fr.whoAmIResp.Features, remote.FeatureWorkflow)
	rt, _, ft := chainServerRuntime(t, fr)
	ft.snapshotResp = remote.Snapshot{
		Heads: map[string]string{"refs/relevo/shop/out": seedRemoteBase},
		Body:  io.NopCloser(strings.NewReader("bundle-bytes")),
	}

	opts := chainServerOpts(t)
	opts.Workflow = "direct-fix"
	res, err := ChainStart(context.Background(), rt, opts)
	if err != nil {
		t.Fatalf("ChainStart: %v", err)
	}
	def, err := workflow.Parse(fr.createChainReq.Workflow)
	if err != nil {
		t.Fatalf("parse posted Workflow: %v", err)
	}
	if def.Name != "direct-fix" {
		t.Errorf("posted Workflow name = %q, want direct-fix, not the default", def.Name)
	}
	if res.Chain.Name != "shop" {
		t.Errorf("Chain.Name = %q, want shop", res.Chain.Name)
	}
}

// TestServerChainMixedVersionRefusesDirectFix pins that a mixed-version server
// never quietly runs the default: a server with the workflow feature but
// older than the fix-direct seed refuses the posted definition in its
// preflight, and that refusal reaches the client as a clear error with
// nothing created.
func TestServerChainMixedVersionRefusesDirectFix(t *testing.T) {
	t.Parallel()

	direct, ok := workflow.Shipped("direct-fix")
	if !ok {
		t.Fatal("Shipped(direct-fix): want true")
	}

	t.Run("new server preflights direct-fix", func(t *testing.T) {
		t.Parallel()

		rt, _, _ := servedChainRuntime(t)
		raw, err := json.Marshal(direct)
		if err != nil {
			t.Fatalf("marshal direct-fix: %v", err)
		}
		req := servedChainRequest(t, rt, "shop", nil)
		req.Workflow, req.Settings = raw, sentRounds(t, rt, raw, nil)
		plan, err := ServedChainPreflight(rt, req)
		if err != nil {
			t.Fatalf("ServedChainPreflight(direct-fix): %v, want the new server to take it", err)
		}
		if plan.def.Name != "direct-fix" {
			t.Errorf("plan definition = %q, want direct-fix, not the default", plan.def.Name)
		}
	})

	t.Run("old seeds refuse the fix-direct step", func(t *testing.T) {
		t.Parallel()

		rt, _, _ := servedChainRuntime(t)
		oldSeeds := make([]string, 0, len(workflow.ShippedSeeds()))
		for _, name := range workflow.ShippedSeeds() {
			if name != "fix-direct" {
				oldSeeds = append(oldSeeds, name)
			}
		}
		env := workflow.Env{
			Actors: rt.RoleRegistry().WorkflowActors(),
			Given:  &workflow.Given{Plans: true},
			Seeds:  oldSeeds,
		}
		problems := workflow.Validate(direct, env)
		joined := make([]string, 0, len(problems))
		for _, p := range problems {
			joined = append(joined, p.String())
		}
		if !strings.Contains(strings.Join(joined, "\n"), "shipped:fix-direct") {
			t.Fatalf("problems = %v, want the old server to refuse the fix-direct seed", joined)
		}
	})

	t.Run("preflight refusal reaches the client", func(t *testing.T) {
		t.Parallel()

		fr := chainServerFake()
		fr.whoAmIResp.Features = append(fr.whoAmIResp.Features, remote.FeatureWorkflow)
		fr.createChainErr = &client.HTTPError{
			Status: http.StatusBadRequest,
			Body:   remote.ErrorBody{Code: remote.CodeInvalid, Message: "step fix-direct: rule 2: seed shipped:fix-direct is not a shipped seed"},
		}
		rt, fg, _ := chainServerRuntime(t, fr)
		opts := chainServerOpts(t)
		opts.Workflow = "direct-fix"

		_, err := ChainStart(context.Background(), rt, opts)
		if err == nil {
			t.Fatal("ChainStart = nil, want the old server's preflight refusal")
		}
		if !strings.Contains(err.Error(), "fix-direct") {
			t.Errorf("err = %q, want it to name the refused fix-direct seed", err.Error())
		}
		if !errors.Is(err, refusal.ErrRefused) {
			t.Errorf("err = %v, want a refusal: an old server's answer is not an internal failure", err)
		}
		if !strings.Contains(err.Error(), "upgrade the server") {
			t.Errorf("err = %q, want it to name the way out", err.Error())
		}
		called := false
		for _, c := range fr.calls {
			if strings.HasPrefix(c, "CreateChain") {
				called = true
			}
		}
		if !called {
			t.Errorf("CreateChain not called: %v, want the posted definition refused", fr.calls)
		}
		if len(fg.createBranchCalls) != 0 {
			t.Errorf("a refused create must cut no local branch: %v", fg.createBranchCalls)
		}
		assertNothingCreated(t, rt, fg, "shop")
	})
}
