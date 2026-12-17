package relevo

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/fuad-daoud/relevo/internal/housekeep"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// chainServerResolveLocal resolves the chain's repository read-only: the
// working directory and its settings.
func chainServerResolveLocal(ctx context.Context, rt Runtime) (string, RepoSettings, error) {
	fail := func(err error) (string, RepoSettings, error) {
		return "", RepoSettings{}, err
	}
	if rt.Remote == nil {
		return fail(ErrRemoteUnavailable)
	}
	if rt.Transport == nil {
		return fail(errors.New("no remote transport configured"))
	}
	// The chain's repository is resolved before the params are computed: the
	// gate param and the chain settings both read the repository's own
	// settings.
	repo, err := os.Getwd()
	if err != nil {
		return fail(fmt.Errorf("resolve working directory: %w", err))
	}
	repoSet, err := RepoSettingsFor(ctx, rt, repo)
	if err != nil {
		return fail(err)
	}
	return repo, repoSet, nil
}

// chainServerResolveBodies computes the workflow params and reads the plan
// bodies read-only. A chain with no cleanup posts the pruned shape an old
// server parses, while one with a cleanup keeps the new keys only a server with
// cleanup support accepts.
func chainServerResolveBodies(ctx context.Context, rt Runtime, opts ChainOptions, def workflow.Definition, repo string, repoSet RepoSettings) (chainServerPlan, error) {
	values, cleanupRes, err := chainParamsFor(def, rt.Policy, opts, repoSet)
	if err != nil {
		return chainServerPlan{}, err
	}
	if def, err = workflow.WithParams(def, values); err != nil {
		return chainServerPlan{}, refusal.New("%v", err)
	}
	def = workflow.PruneEmptyCleanup(def)
	checks := resolve.RoleChecks(rt.RoleRegistry(), "builder")
	plan := chainServerPlan{
		def:        def,
		settings:   chainSettings(rt.Policy, opts, checks, repoSet),
		gateRes:    resolveGateFor(opts.Gate, opts.NoGate, rt.Policy, checks, repoSet),
		cleanupRes: cleanupRes,
		server:     opts.Server,
		repo:       repo,
	}
	// From the same repository value, not a second working-directory probe.
	plan.subdir = housekeep.ResolveSubdir(ctx, rt.Git, repo)
	plan.trimpath = repoSet.Trimpath
	if err := chainValidate(opts); err != nil {
		return chainServerPlan{}, err
	}
	if plan.bodies, err = chainPlanBodies(opts.Plans); err != nil {
		return chainServerPlan{}, err
	}
	if plan.ticket, err = chainTicket(ctx, rt, opts.Ticket, repo); err != nil {
		return chainServerPlan{}, err
	}
	return chainServerResolveRounds(rt, opts, plan, repoSet)
}

// chainServerResolveRounds resolves the members and what every actor the chain
// can reach runs with, from this machine's config: the server adds nothing of
// its own, so what it would refuse about an actor is refused here in the words of
// a local start.
func chainServerResolveRounds(rt Runtime, opts ChainOptions, plan chainServerPlan, repoSet RepoSettings) (chainServerPlan, error) {
	if _, err := chainRepoActorsOrRefuse(rt, plan.def, opts, repoSet); err != nil {
		return chainServerPlan{}, err
	}
	if err := chainRefuseReaderBuilder(plan.def, rt.RoleRegistry().WorkflowActors()); err != nil {
		return chainServerPlan{}, err
	}
	if err := chainValidateWorkflow(rt, plan.def, workflow.Given{Plans: len(plan.bodies) > 0}); err != nil {
		return chainServerPlan{}, err
	}
	members, err := chainNewMembers(rt, opts.Name, plan.def)
	if err != nil {
		return chainServerPlan{}, err
	}
	if err := chainPinsHaveMembers(opts.Name, members, opts.Candidates); err != nil {
		return chainServerPlan{}, err
	}
	pins := chainPinsByActor(opts.Candidates, members)
	if plan.rounds, err = buildChainRounds(rt, plan.def, pins, nil); err != nil {
		return chainServerPlan{}, err
	}
	plan.named = slices.Sorted(maps.Keys(pins))
	if err := checkRoundsToSend(plan.rounds, plan.repo); err != nil {
		return chainServerPlan{}, err
	}
	budget := func(name string) string { return workflow.RenderParams(plan.def, "{{params."+name+"}}") }
	return plan, checkBudgetsToSend(budget, opts.Params, opts.MaxCorrections, opts.Regate)
}

// chainServerResolveGates checks the branch, the mastermind, and the server's
// own features read-only: a server missing what the chain needs is refused
// before anything exists.
func chainServerResolveGates(ctx context.Context, rt Runtime, opts ChainOptions, plan chainServerPlan) (chainServerPlan, remote.WhoAmI, error) {
	fail := func(err error) (chainServerPlan, remote.WhoAmI, error) {
		return chainServerPlan{}, remote.WhoAmI{}, err
	}
	if err := chainServerBranchFree(ctx, rt, plan.repo, opts.Name); err != nil {
		return fail(err)
	}
	var err error
	if plan.mastermind, plan.mastermindID, err = chainServerMasterMind(rt, opts.MasterMindID); err != nil {
		return fail(err)
	}
	who, err := rt.Remote.WhoAmI(ctx, opts.Server)
	if err != nil {
		return fail(err)
	}
	if missing := remote.MissingChainFeatures(who); len(missing) > 0 {
		return fail(fmt.Errorf("server %s cannot run a chain (missing the %s); upgrade it, or start the chain without --server",
			opts.Server, remote.ChainFeatureList(missing)))
	}
	// The same negative applies to a prefix: the server must store the
	// subdirectory it is to join into every member's rounds, and a server
	// without the feature would drop it silently.
	if plan.subdir != "" && !remote.HasFeature(who, remote.FeatureSubdir) {
		return fail(fmt.Errorf("server %s does not carry binding subdirectories (pre-subdir server); upgrade it or start the chain at the repository root", opts.Server))
	}
	if !remote.HasFeature(who, remote.FeatureChainSettings) {
		return fail(NoChainSettingsError(opts.Server))
	}
	// A server without cleanup support never sees the cleanup: the client
	// drops every cleanup step, warning on the start line naming the
	// server, so the chain runs without cleanup and is never refused for it.
	if hasCleanupCommand(plan.def) && !remote.HasFeature(who, remote.FeatureCleanup) {
		plan.def = workflow.DropCleanup(plan.def)
		plan.cleanupWarning = chainCleanupWarning(opts.Server)
	}
	return plan, who, nil
}

// chainServerResolveFacts resolves the git facts a server create needs
// read-only: the base commit, the repository id, and the committing identity.
func chainServerResolveFacts(ctx context.Context, rt Runtime, opts ChainOptions, plan chainServerPlan, who remote.WhoAmI) (chainServerPlan, error) {
	plan.origin = remote.HasFeature(who, remote.FeatureOrigin)
	var err error
	if plan.base, plan.repoID, plan.authorName, plan.authorEmail, err = chainRemoteFacts(ctx, rt, plan.repo, opts.Base); err != nil {
		return chainServerPlan{}, err
	}
	return plan, nil
}
