package relevo

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/housekeep"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// chainWFStart is everything a workflow start resolved before anything existed.
type chainWFStart struct {
	def        workflow.Definition
	settings   chain.Settings
	repoActors map[string]string
	// gateRes is the gate resolution the settings were built from, so the
	// start's ChainResult names the tier that supplied the check.
	gateRes resolve.GateResolution
	// cleanupRes is the cleanup resolution the start line reports.
	cleanupRes  CleanupResolution
	repo        string
	ticket      string
	bodies      [][]byte
	in          workflow.StartInputs
	planned     []chain.PlannedMember
	members     []chainMember
	resolutions map[string]resolve.Resolution
	// rounds is what every actor of def runs with until the chain ends.
	rounds       remote.ChainRoundSettings
	placements   map[string]resolve.PlacementResolution
	remote       *chainRemotePlan
	mastermind   store.Endpoint
	mastermindID string
	keeper       string
	// subdir is the repository offset the start's repository was reached
	// from: a local chain joins it into every member's round directory.
	subdir string
}

// chainStartWorkflow starts a chain on this machine that runs def: it resolves
// the params and validates the definition, cuts the worktree, creates one
// member per actor the workflow uses, and stores the definition with the
// engine's start state.
func chainStartWorkflow(ctx context.Context, rt Runtime, opts ChainOptions, def workflow.Definition) (ChainResult, error) {
	plan, err := chainResolveWorkflowStart(ctx, rt, opts, def)
	if err != nil {
		return ChainResult{}, err
	}
	return chainCreateWorkflow(ctx, rt, opts, plan)
}

// chainResolveWorkflowStart runs every precondition of a workflow start
// read-only.
func chainResolveWorkflowStart(ctx context.Context, rt Runtime, opts ChainOptions, def workflow.Definition) (chainWFStart, error) {
	plan, err := chainResolveWorkflowBase(ctx, rt, opts, def)
	if err != nil {
		return chainWFStart{}, err
	}
	if plan, err = chainResolveWorkflowMembers(ctx, rt, opts, plan); err != nil {
		return chainWFStart{}, err
	}
	if plan, err = chainResolveWorkflowPlacements(ctx, rt, opts, plan); err != nil {
		return chainWFStart{}, err
	}
	return chainResolveWorkflowRemote(ctx, rt, opts, plan)
}

// chainResolveWorkflowBase resolves the repository and the definition's params
// read-only, seeding the start plan.
func chainResolveWorkflowBase(ctx context.Context, rt Runtime, opts ChainOptions, def workflow.Definition) (chainWFStart, error) {
	// The chain's repository is resolved before the params are computed: the
	// gate param and the chain settings both read the repository's own
	// settings.
	repo, err := os.Getwd()
	if err != nil {
		return chainWFStart{}, fmt.Errorf("resolve working directory: %w", err)
	}
	repoSet, err := RepoSettingsFor(ctx, rt, repo)
	if err != nil {
		return chainWFStart{}, err
	}
	values, cleanupRes, err := chainParamsFor(def, rt.Policy, opts, repoSet)
	if err != nil {
		return chainWFStart{}, err
	}
	if def, err = workflow.WithParams(def, values); err != nil {
		return chainWFStart{}, refusal.New("%v", err)
	}
	def = workflow.PruneEmptyCleanup(def)
	checks := resolve.RoleChecks(rt.RoleRegistry(), "builder")
	plan := chainWFStart{
		def:        def,
		settings:   chainSettings(rt.Policy, opts, checks, repoSet),
		gateRes:    resolveGateFor(opts.Gate, opts.NoGate, rt.Policy, checks, repoSet),
		cleanupRes: cleanupRes,
	}
	// An unknown entry actor is refused naming the entry before validation.
	plan.repoActors, err = chainRepoActorsOrRefuse(rt, def, opts, repoSet)
	if err != nil {
		return chainWFStart{}, err
	}
	if err := chainRefuseReaderBuilder(def, rt.RoleRegistry().WorkflowActors()); err != nil {
		return chainWFStart{}, err
	}

	plan.repo = repo
	// The subdirectory is resolved from the same repository value as the repo
	// above: a second probe from the caller's shell could name a prefix the
	// chain's commit and cut never saw.
	plan.subdir = housekeep.ResolveSubdir(ctx, rt.Git, repo)
	return plan, nil
}

// chainResolveWorkflowMembers resolves the workflow's members read-only: the
// plans, the member names, and each member's actor.
func chainResolveWorkflowMembers(ctx context.Context, rt Runtime, opts ChainOptions, plan chainWFStart) (chainWFStart, error) {
	if err := chainValidateWorkflowOpts(opts); err != nil {
		return chainWFStart{}, err
	}
	var err error
	if plan.ticket, err = chainTicket(ctx, rt, opts.Ticket, plan.repo); err != nil {
		return chainWFStart{}, err
	}
	if plan.bodies, err = chainPlanBodiesFor(opts); err != nil {
		return chainWFStart{}, err
	}
	given := workflow.Given{Plans: len(plan.bodies) > 0}
	if err := chainValidateWorkflow(rt, plan.def, given); err != nil {
		return chainWFStart{}, err
	}

	if plan.planned, err = chain.MemberNames(opts.Name, plan.def, rt.RoleRegistry().WorkflowActors()); err != nil {
		return chainWFStart{}, err
	}
	plan.keeper = chain.WriterKeeper(plan.def, workflow.UsedActors(plan.def), rt.RoleRegistry().WorkflowActors())
	if plan.members, err = chainNewMembers(rt, opts.Name, plan.def); err != nil {
		return chainWFStart{}, err
	}
	if plan.rounds, err = buildChainRounds(rt, plan.def, chainPinsByActor(opts.Candidates, plan.members), nil); err != nil {
		return chainWFStart{}, err
	}
	if rt, err = rt.withChainRounds(plan.rounds); err != nil {
		return chainWFStart{}, err
	}
	if plan.resolutions, err = chainResolveActors(rt, plan.members, plan.repoActors, opts.Candidates); err != nil {
		return chainWFStart{}, err
	}
	return plan, nil
}

// chainNewMembers is the members a chain called name starts with, refusing a name
// their suffixes leave no room for and one that is taken.
func chainNewMembers(rt Runtime, name string, def workflow.Definition) ([]chainMember, error) {
	planned, err := chain.MemberNames(name, def, rt.RoleRegistry().WorkflowActors())
	if err != nil {
		return nil, err
	}
	if cap := chain.NameCap(name, planned); len(name) > cap {
		return nil, refusal.New("chain name %q exceeds %d characters (the longest member suffix is %s)", name, cap, chain.LongestMemberSuffix(name, planned))
	}
	members, err := chainMembersOf(rt, name, def)
	if err != nil {
		return nil, err
	}
	return members, chainFreeNames(rt, members)
}

// chainResolveWorkflowPlacements resolves every member's placement read-only
// and records the caller's mastermind and the engine's start inputs.
func chainResolveWorkflowPlacements(ctx context.Context, rt Runtime, opts ChainOptions, plan chainWFStart) (chainWFStart, error) {
	synth := chainStartPlan{repo: plan.repo, ticket: plan.ticket, members: plan.members, resolutions: plan.resolutions}
	var err error
	if plan.placements, err = chainResolvePlacements(ctx, rt, opts, synth); err != nil {
		return chainWFStart{}, err
	}
	for part, p := range plan.placements {
		res := plan.resolutions[part]
		res.Placement = p
		plan.resolutions[part] = res
	}

	rec, haveRec, err := resolveVerbMasterMind(rt, opts.MasterMindID)
	if err != nil {
		return chainWFStart{}, err
	}
	if !haveRec {
		return chainWFStart{}, ErrNoMasterMindSession
	}
	plan.mastermindID = rec.ID
	plan.mastermind = recordEndpoint(rec)

	items := make([]string, len(plan.bodies))
	for i := range plan.bodies {
		items[i] = rt.Store.ChainPlanPath(opts.Name, i+1)
	}
	plan.in = workflow.StartInputs{Plans: items}
	return plan, nil
}

// chainResolveWorkflowRemote preflights a placed writer read-only: the remote
// builder's create facts, refusing a check step the server cannot run.
func chainResolveWorkflowRemote(ctx context.Context, rt Runtime, opts ChainOptions, plan chainWFStart) (chainWFStart, error) {
	if !plan.placements[chain.MemberBuilder].Local() {
		ropts := opts
		ropts.BuilderActor = plan.keeper
		synth := chainStartPlan{repo: plan.repo, ticket: plan.ticket, members: plan.members, resolutions: plan.resolutions}
		var err error
		if plan.remote, err = chainRemotePreflight(ctx, rt, ropts, synth, plan.placements[chain.MemberBuilder]); err != nil {
			return chainWFStart{}, err
		}
		if chainHasCheckStep(plan.def) && !remote.HasFeature(plan.remote.who, remote.FeatureCheck) {
			return chainWFStart{}, refusal.New("chain %s places a writer on server %s, which lacks the %q feature", plan.planned[0].Name, plan.remote.server, remote.FeatureCheck)
		}
		if err := checkWriterToSend(plan.rounds, plan.keeper, plan.def, plan.repo); err != nil {
			return chainWFStart{}, err
		}
	}
	return plan, nil
}

// chainRefuseReaderBuilder refuses a workflow whose builder param names an
// actor that is not a writer: that param names the member that owns the
// chain's tree, so a reader there would leave the chain with no writer member
// at all.
func chainRefuseReaderBuilder(def workflow.Definition, actors map[string]workflow.ActorInfo) error {
	p, ok := def.Params["builder"]
	if !ok || p.Kind != workflow.ParamString {
		return nil
	}
	name := workflow.RenderParams(def, "{{params.builder}}")
	if info, ok := actors[name]; ok && info.Shape != workflow.ShapeWriter {
		return refusal.New("chain builder actor %q must be a writer actor, not a reader", name)
	}
	return nil
}

// chainValidateWorkflowOpts refuses a bad name or feature choice before
// anything exists. The chain-name cap is the workflow's own, so it is
// checked after the members are resolved.
func chainValidateWorkflowOpts(opts ChainOptions) error {
	if err := store.ValidName(opts.Name); err != nil {
		return refusal.New("%v", err)
	}
	if err := RequireFeatureChoice(opts.Feature, opts.NoFeature, false); err != nil {
		return err
	}
	if opts.Feature != "" {
		if err := store.ValidFeature(opts.Feature); err != nil {
			return err
		}
	}
	return nil
}

// chainPlanBodiesFor reads the plan copies a workflow start holds. The
// workflow's own input rule decides how many are allowed.
func chainPlanBodiesFor(opts ChainOptions) ([][]byte, error) {
	if len(opts.Plans) == 0 {
		return nil, nil
	}
	return chainPlanBodies(opts.Plans)
}

// chainValidateWorkflow validates a workflow against the runtime's actors,
// refusing with a missing actor's problem ahead of the first problem.
func chainValidateWorkflow(rt Runtime, def workflow.Definition, given workflow.Given) error {
	env := workflow.Env{
		Actors: rt.RoleRegistry().WorkflowActors(),
		Given:  &given,
		Seeds:  workflow.ShippedSeeds(),
	}
	return chainRefuseProblems(def, workflow.Validate(def, env))
}

// chainValidateSent is chainValidateWorkflow for a chain another machine sent.
// It sends the actors the chain can reach and no other, so one that only a step
// cut by the params names is unknown here and no problem: the sender, which has
// it, checked that step.
func chainValidateSent(rt Runtime, def workflow.Definition, given workflow.Given) error {
	used := workflow.UsedActors(def)
	env := workflow.Env{Actors: rt.RoleRegistry().WorkflowActors(), Given: &given, Seeds: workflow.ShippedSeeds()}
	problems := slices.DeleteFunc(workflow.Validate(def, env), func(p workflow.Problem) bool {
		actor := workflow.RenderParams(def, def.Steps[p.Step].Run)
		return chainUnknownActor(p) && !slices.Contains(used, actor)
	})
	return chainRefuseProblems(def, problems)
}

func chainUnknownActor(p workflow.Problem) bool {
	return p.Rule == workflow.RuleKind && strings.Contains(p.Detail, "unknown actor")
}

func chainRefuseProblems(def workflow.Definition, problems []workflow.Problem) error {
	for _, p := range problems {
		if chainUnknownActor(p) {
			return refusal.Classed(resolve.ErrUnknownRole, fmt.Sprintf("%s (define it with: relevo config set actors.%s ...)", p, workflow.RenderParams(def, def.Steps[p.Step].Run)))
		}
	}
	if len(problems) > 0 {
		return refusal.New("%s", problems[0])
	}
	return nil
}

// chainWorkflowMembers converts the planned members into the chainMember shape
// the member builders take. The keeper writer takes the builder part; the
// shipped workflow's reviewer, planner and security params name their parts;
// every other actor keeps its own name as its part.
func chainWorkflowMembers(def workflow.Definition, planned []chain.PlannedMember, keeper string) []chainMember {
	parts := chain.DefaultParts(def)
	out := make([]chainMember, 0, len(planned))
	for _, m := range planned {
		shape := store.ShapeReader
		if m.Writer {
			shape = store.ShapeWriter
		}
		part := m.Actor
		if p, ok := parts[m.Actor]; ok {
			part = p
		}
		if keeper != "" && m.Actor == keeper {
			part = chain.MemberBuilder
		}
		out = append(out, chainMember{part: part, name: m.Name, actor: m.Actor, shape: shape, writer: m.Writer})
	}
	// The legacy four keep their order, so a terminal delivery names the
	// member it always did; every other actor follows in planned order.
	slices.SortStableFunc(out, func(a, b chainMember) int {
		return chainPartRank(a.part) - chainPartRank(b.part)
	})
	return out
}

// chainPartRank orders a member's part after the legacy four, which come
// first. Any other part is last.
func chainPartRank(part string) int {
	switch part {
	case chain.MemberBuilder:
		return 0
	case chain.MemberReviewer:
		return 1
	case chain.MemberPlanner:
		return 2
	case chain.MemberSecurity:
		return 3
	}
	return 4
}

// chainHasCheckStep reports whether a workflow has any check step with a
// non-empty rendered command.
func chainHasCheckStep(def workflow.Definition) bool {
	for _, s := range def.Steps {
		if s.Check != "" && workflow.RenderParams(def, s.Check) != "" {
			return true
		}
	}
	return false
}

// chainPreparedWorkflow holds the artifacts of a prepared workflow start before
// database persistence.
type chainPreparedWorkflow struct {
	opts    ChainOptions
	plan    chainWFStart
	rowBase chainBase
	row     db.ChainRow
	built   []store.Binding
	start   workflow.State
	acts    []workflow.Action
	remote  bool
	gate    string
	unwind  func()
}

func chainBuildStartMembers(ctx context.Context, rt Runtime, opts ChainOptions, plan chainWFStart) ([]store.Binding, chainBase, func(), bool, error) {
	remote := len(plan.placements) > 0 && !plan.placements[chain.MemberBuilder].Local()
	if remote {
		synth := chainStartPlan{
			settings: plan.settings, repo: plan.repo, ticket: plan.ticket,
			bodies: plan.bodies, members: plan.members, resolutions: plan.resolutions, remote: plan.remote,
		}
		wb, unwind, err := chainBuildRemoteBuilder(ctx, rt, opts, synth)
		if err != nil {
			return nil, chainBase{}, nil, true, err
		}
		readersBase := chainBase{
			cwd: plan.repo, mastermind: plan.mastermind, mastermindID: plan.mastermindID,
			repo: plan.repo, repoRef: captureRepo(ctx, rt, plan.repo), feature: opts.Feature, ticket: plan.ticket,
			worktree: plan.repo,
		}
		var readers []chainMember
		for _, m := range plan.members {
			if !m.writer {
				readers = append(readers, m)
			}
		}
		rb, err := chainBuildMembers(ctx, rt, readers, plan.resolutions, readersBase, plan.settings, len(plan.bodies))
		if err != nil {
			unwind()
			return nil, chainBase{}, nil, true, err
		}
		rowBase := readersBase
		rowBase.worktree = ""
		rowBase.branch = "relevo/" + opts.Name
		rowBase.commit = plan.remote.base
		return append([]store.Binding{wb}, rb...), rowBase, unwind, true, nil
	}

	worktree, branch, commit, baseRef, err := cutWorktree(ctx, rt, opts.Name, plan.repo, opts.Base)
	if err != nil {
		return nil, chainBase{}, nil, false, err
	}
	rowBase := chainBase{
		cwd: worktree, mastermind: plan.mastermind, mastermindID: plan.mastermindID,
		repo: plan.repo, repoRef: captureRepo(ctx, rt, plan.repo), feature: opts.Feature, ticket: plan.ticket,
		subdir:   plan.subdir,
		worktree: worktree, branch: branch, commit: commit, baseRef: baseRef,
	}
	locals, berr := chainBuildMembers(ctx, rt, plan.members, plan.resolutions, rowBase, plan.settings, len(plan.bodies))
	if berr != nil {
		chainRollback(ctx, rt, plan.repo, worktree, branch)
		return nil, chainBase{}, nil, false, berr
	}
	return locals, rowBase, nil, false, nil
}

// chainPrepareWorkflow is the preparation half of a workflow start,
// without the state lock.
func chainPrepareWorkflow(ctx context.Context, rt Runtime, opts ChainOptions, plan chainWFStart) (chainPreparedWorkflow, error) {
	built, rowBase, unwind, remote, err := chainBuildStartMembers(ctx, rt, opts, plan)
	if err != nil {
		return chainPreparedWorkflow{}, err
	}
	gate := ""
	if remote {
		gate = chain.SingleCheckCommand(plan.def)
	}
	for i := range built {
		if chainMemberWriter(plan.members, built[i].Name) {
			built[i].Gate = gate
			built[i].Regate = 0
		}
	}

	planPaths := make([]string, len(plan.bodies))
	for i := range plan.bodies {
		planPaths[i] = rt.Store.ChainPlanPath(opts.Name, i+1)
	}
	now := time.Now
	if rt.Now != nil {
		now = rt.Now
	}
	row, err := chainRow(opts, plan.settings, plan.rounds, plan.members, rowBase, planPaths, now())
	if err != nil {
		if !remote {
			chainRollback(ctx, rt, plan.repo, rowBase.worktree, rowBase.branch)
		} else if unwind != nil {
			unwind()
		}
		return chainPreparedWorkflow{}, err
	}
	defJSON, err := json.Marshal(plan.def)
	if err != nil {
		if !remote {
			chainRollback(ctx, rt, plan.repo, rowBase.worktree, rowBase.branch)
		} else if unwind != nil {
			unwind()
		}
		return chainPreparedWorkflow{}, fmt.Errorf("encode chain workflow: %w", err)
	}
	start, acts := workflow.Start(plan.def, plan.in)
	stateJSON, err := json.Marshal(start)
	if err != nil {
		if !remote {
			chainRollback(ctx, rt, plan.repo, rowBase.worktree, rowBase.branch)
		} else if unwind != nil {
			unwind()
		}
		return chainPreparedWorkflow{}, fmt.Errorf("encode chain state: %w", err)
	}
	row.WorkflowJSON = defJSON
	row.StateJSON = stateJSON
	row.Status = string(start.Status)
	row.Plans = len(planPaths)
	row.Plan = 1
	applyChainLegacy(&row, plan.def, start)

	return chainPreparedWorkflow{
		opts: opts, plan: plan, rowBase: rowBase, row: row,
		built: built, start: start, acts: acts, remote: remote,
		gate: gate, unwind: unwind,
	}, nil
}

// chainPersistAndStartWorkflow writes the row, members and notes under the
// caller's transaction, copies plans, and runs the start actions.
func chainPersistAndStartWorkflow(ctx context.Context, rt Runtime, tx *store.Tx, prep chainPreparedWorkflow) (ChainResult, error) {
	if err := tx.CreateChain(prep.row, prep.built); err != nil {
		return ChainResult{}, err
	}
	if err := chainAppendPickNotes(tx, rt, prep.plan.members, prep.plan.resolutions); err != nil {
		return ChainResult{}, err
	}
	stored, err := chainStoredMembers(rt, prep.plan.members)
	if err != nil {
		return ChainResult{}, err
	}
	if err := chainCopyPlans(rt, prep.opts.Name, prep.plan.bodies); err != nil {
		return ChainResult{}, fmt.Errorf("chain %q started, but copying its plans failed: %w", prep.opts.Name, err)
	}

	st := prep.start
	for _, act := range prep.acts {
		if err := chainRunAction(ctx, rt, tx, prep.row, prep.plan.def, prep.start, &st, workflow.Event{}, act); err != nil {
			return ChainResult{}, err
		}
	}
	return chainStartResult(tx, prep, prep.row, stored), nil
}

func chainCreateWorkflow(ctx context.Context, rt Runtime, opts ChainOptions, plan chainWFStart) (ChainResult, error) {
	rt, err := rt.withChainRounds(plan.rounds)
	if err != nil {
		return ChainResult{}, err
	}
	prep, err := chainPrepareWorkflow(ctx, rt, opts, plan)
	if err != nil {
		return ChainResult{}, err
	}
	defer func() {
		if prep.unwind != nil {
			prep.unwind()
		}
	}()

	var res ChainResult
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		var perr error
		res, perr = chainPersistAndStartWorkflow(ctx, rt, tx, prep)
		return perr
	}); err != nil {
		if !prep.remote {
			chainRollback(ctx, rt, plan.repo, prep.rowBase.worktree, prep.rowBase.branch)
		}
		return ChainResult{}, err
	}
	prep.unwind = nil
	if prep.remote {
		if err := chainSendPending(ctx, rt); err != nil {
			return ChainResult{}, fmt.Errorf("chain %q started, but its remote member could not be handed its round: %w", prep.opts.Name, err)
		}
	}
	return res, nil
}

// chainRunStartActions runs a start's actions in one critical section, after
// the row exists.
func chainRunStartActions(ctx context.Context, rt Runtime, name string, def workflow.Definition, start workflow.State, acts []workflow.Action) error {
	return rt.Store.WithLock(func(tx *store.Tx) error {
		c, err := tx.Chain(name)
		if err != nil {
			return err
		}
		st, err := chain.WorkflowState(c)
		if err != nil {
			return err
		}
		for _, act := range acts {
			if err := chainRunAction(ctx, rt, tx, c, def, st, &st, workflow.Event{}, act); err != nil {
				return err
			}
		}
		return nil
	})
}

func chainMemberWriter(members []chainMember, name string) bool {
	for _, m := range members {
		if m.name == name {
			return m.writer
		}
	}
	return false
}
