package relevo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// chainServerPlan is everything a server-chain start resolved before anything
// existed: the policy settings, the plans, the member names, the caller's
// mastermind, the git facts the create needs and the server's answer about
// itself.
type chainServerPlan struct {
	settings chain.Settings
	// gateRes is the gate resolution the settings were built from, so the
	// start's ChainResult names the tier that supplied the check.
	gateRes      resolve.GateResolution
	repo         string
	ticket       string
	bodies       [][]byte
	mastermind   store.Endpoint
	mastermindID string
	base         string
	repoID       string
	authorName   string
	authorEmail  string
	server       string
	// subdir is the prefix the create carries: the server joins the stored
	// value into every member's round directory it cuts.
	subdir string
	// trimpath is the effective trimpath setting the create carries: ""
	// (absent) reads trimmed, "off" opts out, and omitempty keeps an unset
	// value off the wire.
	trimpath string
	// origin is whether the server advertises FeatureOrigin, deciding whether
	// the client mints the member ids the create carries.
	origin bool
	// def is the resolved and parameterized workflow definition.
	def workflow.Definition
	// rounds is what every actor of def runs with on the server, and named the
	// actors whose first candidate the caller named.
	rounds remote.ChainRoundSettings
	named  []string
	// cleanupRes is the cleanup resolution the params were built from, so a
	// server without cleanup support can warn naming itself.
	cleanupRes CleanupResolution
	// cleanupWarning names a server without cleanup support that the chain
	// runs without: "" means the server runs the cleanup as posted.
	cleanupWarning string
}

// chainServerIDs is the client's own identifiers for a server chain: the
// installation id the create names and one record id per member's actor.
type chainServerIDs struct {
	installation string
	byActor      map[string]string
}

// chainStartServer starts a chain on a server: the local refusals run first,
// then one create hands the whole chain and its base bundle over, and this
// machine records a mirror of the row and its members.
func chainStartServer(ctx context.Context, rt Runtime, opts ChainOptions, def workflow.Definition) (ChainResult, error) {
	plan, err := chainServerResolve(ctx, rt, opts, def)
	if err != nil {
		return ChainResult{}, err
	}
	res, err := chainServerCreate(ctx, rt, opts, plan)
	if err == nil && res.Chain.Status == string(chain.StatusHalted) {
		return ChainResult{}, fmt.Errorf("chain %s is saved on %s, but halted: %s; `relevo chain --resume --name %s` starts it once the cause is fixed", opts.Name, plan.server, res.Chain.Reason, opts.Name)
	}
	return res, err
}

// chainServerResolve runs every refusal a server-chain start can make without
// touching the server's state. It reads git and the server; it creates
// nothing.
func chainServerResolve(ctx context.Context, rt Runtime, opts ChainOptions, def workflow.Definition) (chainServerPlan, error) {
	repo, repoSet, err := chainServerResolveLocal(ctx, rt)
	if err != nil {
		return chainServerPlan{}, err
	}
	plan, err := chainServerResolveBodies(ctx, rt, opts, def, repo, repoSet)
	if err != nil {
		return chainServerPlan{}, err
	}
	var who remote.WhoAmI
	if plan, who, err = chainServerResolveGates(ctx, rt, opts, plan); err != nil {
		return chainServerPlan{}, err
	}
	if err := checkWorkflowToSend(plan.def, plan.repo); err != nil {
		return chainServerPlan{}, err
	}
	return chainServerResolveFacts(ctx, rt, opts, plan, who)
}

// chainServerBranchFree refuses a start whose branch relevo/<name> already
// exists: the mirror needs to cut it, so an existing one is a conflict rather
// than something to adopt.
func chainServerBranchFree(ctx context.Context, rt Runtime, repo, name string) error {
	if rt.Git == nil {
		return ErrGitRequired
	}
	branch := "relevo/" + name
	exists, err := rt.Git.BranchExists(ctx, repo, branch)
	if err != nil {
		return fmt.Errorf("branch %s: %w", branch, err)
	}
	if exists {
		return fmt.Errorf("branch %s exists; delete it or pick another name", branch)
	}
	return nil
}

// chainServerMasterMind resolves the caller's mastermind record for the
// mirror, exactly as the local start does.
func chainServerMasterMind(rt Runtime, id string) (store.Endpoint, string, error) {
	rec, have, err := resolveVerbMasterMind(rt, id)
	if err != nil {
		return store.Endpoint{}, "", err
	}
	if !have {
		return store.Endpoint{}, "", ErrNoMasterMindSession
	}
	ep := recordEndpoint(rec)
	return ep, rec.ID, nil
}

// chainServerCreate hands the resolved chain to the server and records the
// mirror here. The order is pinned: the out ref and the base bundle, the
// create, then the local branch, the plan copies, and the mirror row with its
// members. A local step that fails after the server answered deletes the branch
// this call created and asks for the same command again -- the server dedupes
// the retry.
func chainServerCreate(ctx context.Context, rt Runtime, opts ChainOptions, plan chainServerPlan) (ChainResult, error) {
	name := opts.Name
	base := plan.base
	branch := "relevo/" + name

	bundle, closeBundle, err := chainServerBundle(ctx, rt, plan.repo, name, base)
	if err != nil {
		return ChainResult{}, err
	}
	defer closeBundle()
	ids, err := chainServerBindingIDs(rt, plan)
	if err != nil {
		return ChainResult{}, err
	}
	req, err := chainServerRequest(opts, plan, ids)
	if err != nil {
		return ChainResult{}, err
	}
	view, err := rt.Remote.CreateChain(ctx, plan.server, req, bundle)
	if err != nil {
		return ChainResult{}, chainServerCreateError(err)
	}

	branchCreated := false
	localFail := func(err error) (ChainResult, error) {
		if branchCreated {
			_ = rt.Git.DeleteBranch(ctx, plan.repo, branch)
		}
		return ChainResult{}, fmt.Errorf("chain %s was accepted by %s but this machine could not record it: %w; run the same relevo chain command again to record it",
			name, plan.server, err)
	}
	if err := rt.Git.CreateBranch(ctx, plan.repo, branch, base); err != nil {
		if errors.Is(err, git.ErrBranchExists) {
			err = fmt.Errorf("branch %s exists; delete it or pick another name", branch)
		}
		// A taken branch or a deadline classifies as the served create's
		// own refusal; anything else failed after the server accepted, so
		// the same command reruns to record the mirror.
		if mapped := chainServerCreateError(err); errors.Is(mapped, git.ErrBranchExists) || errors.Is(mapped, ErrChainCreateTimeout) {
			return ChainResult{}, mapped
		}
		return localFail(err)
	}
	branchCreated = true

	planPaths := make([]string, len(plan.bodies))
	for i := range plan.bodies {
		planPaths[i] = rt.Store.ChainPlanPath(name, i+1)
	}
	// The plan copies land before the row that records the chain: a copy
	// failure then leaves at most stray copy files, which a re-run overwrites,
	// and never a mirror row naming plans that are not there.
	if err := chainCopyPlans(rt, name, plan.bodies); err != nil {
		return localFail(err)
	}
	now := time.Now
	if rt.Now != nil {
		now = rt.Now
	}
	row, err := chainMirrorRow(opts, plan, view, planPaths, now())
	if err != nil {
		return localFail(err)
	}
	members := chainMirrorMembers(ctx, rt, opts, plan, view, ids)
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		return tx.CreateChain(row, members)
	}); err != nil {
		return localFail(err)
	}
	stored, err := chainMirrorStored(rt, members)
	if err != nil {
		return ChainResult{}, err
	}
	cleanup, cleanupSource, cleanupAfter := chain.CleanupReport(plan.def,
		plan.cleanupRes.Command, plan.cleanupRes.Source, plan.cleanupRes.After, opts.Params)
	return ChainResult{Chain: row, Members: stored, Plans: len(plan.bodies), Check: chain.BuilderCheck(stored, name), CheckSource: plan.gateRes.Source,
		Cleanup: cleanup, CleanupSource: cleanupSource, CleanupAfter: cleanupAfter, CleanupWarning: plan.cleanupWarning, Notice: view.Notice}, nil
}

// chainMirrorStored loads the mirror bindings from the store, so the result
// carries the fields the store stamps.
func chainMirrorStored(rt Runtime, members []store.Binding) ([]store.Binding, error) {
	out := make([]store.Binding, 0, len(members))
	for _, m := range members {
		b, err := rt.Store.Load(m.Name)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

// ErrChainCreateTimeout reports a chain create that hit a deadline cutting
// the branch or checking out the worktree, on either side of the wire. The
// create left nothing the retry cannot redo, so the CLI answers not_available
// with the same command as the way out.
var ErrChainCreateTimeout = errors.New("chain create timed out")

// chainBranchExistsText is the local wording every branch cut reports when
// the branch is taken: the cut sites build it without the sentinel, so the
// classifier below recognises the text instead.
const chainBranchExistsText = "exists; delete it or pick another name"

// chainServerCreateError rebuilds the typed refusal from the create's own
// failure: unknown_actor for the actor the server cannot resolve, the
// server's timeout (or a local deadline) as a retryable timeout, and the
// served or local branch collision as the branch conflict, and a create the
// server judged invalid as a refusal, because that is the server's answer and
// not a failure of relevo's own. Anything else returns
// pickRefusalFromWire(err).
func chainServerCreateError(err error) error {
	var httpErr *client.HTTPError
	if errors.As(err, &httpErr) {
		switch {
		case httpErr.Status == http.StatusBadRequest && httpErr.Body.Code == remote.CodeUnknownActor:
			return refusal.Classed(resolve.ErrUnknownRole, httpErr.Body.Message)
		case httpErr.Status == http.StatusRequestTimeout:
			msg := httpErr.Body.Message
			if msg == "" {
				msg = httpErr.Error()
			}
			return refusal.Classed(ErrChainCreateTimeout, msg)
		case httpErr.Status == http.StatusConflict && strings.Contains(httpErr.Body.Message, "already exists"):
			return refusal.Classed(git.ErrBranchExists, httpErr.Body.Message)
		case httpErr.Status == http.StatusBadRequest && httpErr.Body.Code == remote.CodeInvalid && strings.Contains(httpErr.Body.Message, "archived"):
			return refusal.New("%s", httpErr.Body.Message)
		case httpErr.Status == http.StatusBadRequest && httpErr.Body.Code == remote.CodeInvalid && strings.Contains(httpErr.Body.Message, "upgrade the older relevo"):
			// The server's own words say what to upgrade, as ServedChainPreflight
			// writes them: a second hint would point another way.
			return refusal.New("the server refused this chain: %s", httpErr.Body.Message)
		case httpErr.Status == http.StatusBadRequest && httpErr.Body.Code == remote.CodeInvalid:
			return refusal.New("the server refused this chain: %s; a server older than this client may not know its workflow, so upgrade the server if it is older", httpErr.Body.Message)
		}
	}
	if typed, ok := chainSettingsRefused(err); ok {
		return typed
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return refusal.Classed(ErrChainCreateTimeout, err.Error())
	case errors.Is(err, git.ErrBranchExists):
		return err
	case strings.Contains(err.Error(), chainBranchExistsText):
		return refusal.Classed(git.ErrBranchExists, err.Error())
	}
	return pickRefusalFromWire(err)
}

// chainSettingsRefused is a server's answer about the settings sent with a chain
// as the refusal it is, when pickRefusalFromWire has no type for it.
func chainSettingsRefused(err error) (error, bool) {
	var httpErr *client.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusUnprocessableEntity {
		return nil, false
	}
	if typed := pickRefusalFromWire(err); !errors.Is(err, typed) {
		return typed, true
	}
	switch httpErr.Body.Code {
	case remote.CodeTierAboveMax:
		return refusal.Classed(resolve.ErrTierAboveMax, httpErr.Body.Message), true
	case remote.CodeInvalid:
		return refusal.New("the server refused this chain: %s", httpErr.Body.Message), true
	}
	return nil, false
}

// chainServerBundle names the out ref at base and snapshots it, the two steps
// a remote send makes before it ships a round. The bundle the snapshot
// carries is what the server cuts the builder's worktree from; a snapshot that
// is empty sends no bundle part. The returned closer releases the snapshot
// body.
func chainServerBundle(ctx context.Context, rt Runtime, repo, name, base string) (io.Reader, func(), error) {
	outRef := "refs/relevo/" + name + "/out"
	if err := rt.Git.UpdateRef(ctx, repo, outRef, base, ""); err != nil {
		return nil, nil, fmt.Errorf("update ref %s: %w", outRef, err)
	}
	snap, err := rt.Transport.Snapshot(ctx, repo, []string{outRef}, "")
	if err != nil {
		return nil, nil, fmt.Errorf("snapshot %s: %w", outRef, err)
	}
	closer := func() {
		if snap.Body != nil {
			_ = snap.Body.Close()
		}
	}
	var bundle io.Reader
	if !snap.Empty && snap.Body != nil {
		bundle = snap.Body
	}
	return bundle, closer, nil
}

// chainServerRequest is the create a server-chain start posts: the workflow, what
// every actor of it runs with, the plans as text, the labels, the author and the
// client's ids.
func chainServerRequest(opts ChainOptions, plan chainServerPlan, ids chainServerIDs) (remote.CreateChainRequest, error) {
	wf, err := json.Marshal(plan.def)
	if err != nil {
		return remote.CreateChainRequest{}, fmt.Errorf("encode chain workflow: %w", err)
	}
	return remote.CreateChainRequest{
		Name:               opts.Name,
		RepoID:             plan.repoID,
		BaseCommit:         plan.base,
		Plans:              chainPlanTexts(plan.bodies),
		Settings:           plan.rounds,
		Named:              plan.named,
		Feature:            opts.Feature,
		Ticket:             plan.ticket,
		Subdir:             plan.subdir,
		Trimpath:           plan.trimpath,
		Author:             &remote.GitIdentity{Name: plan.authorName, Email: plan.authorEmail},
		ClientInstallation: ids.installation,
		Workflow:           wf,
		ClientActorIDs:     ids.byActor,
	}, nil
}

// chainPinsByActor rekeys part-keyed pins by actor, as a chain's settings are. A
// pin naming a part the definition has no member for stays under its own key.
func chainPinsByActor(pins map[string]string, members []chainMember) map[string]string {
	if len(pins) == 0 {
		return nil
	}
	out := make(map[string]string, len(pins))
	for part, token := range pins {
		key := part
		for _, m := range members {
			if m.part == part {
				key = m.actor
				break
			}
		}
		out[key] = token
	}
	return out
}

// chainServerBindingIDs mints the client's identifiers for the create, by actor,
// when the server advertises FeatureOrigin. A pre-origin server gets none.
func chainServerBindingIDs(rt Runtime, plan chainServerPlan) (chainServerIDs, error) {
	if !plan.origin {
		return chainServerIDs{}, nil
	}
	inst, err := installation.Load(rt.Store.Root())
	if err != nil {
		return chainServerIDs{}, err
	}
	used := workflow.UsedActors(plan.def)
	byActor := make(map[string]string, len(used))
	for _, actor := range used {
		byActor[actor] = db.NewID()
	}
	return chainServerIDs{installation: inst.ID, byActor: byActor}, nil
}

func chainPlanTexts(bodies [][]byte) []string {
	out := make([]string, len(bodies))
	for i, b := range bodies {
		out[i] = string(b)
	}
	return out
}

// chainMirrorRow is the client's mirror of a server chain's row: the server's
// state, this machine's plan copies and settings, and the server that drives
// it. The worktree is empty, since the server holds the builder's tree.
func chainMirrorRow(opts ChainOptions, plan chainServerPlan, view remote.ChainView, planPaths []string, now time.Time) (db.ChainRow, error) {
	paths, err := json.Marshal(planPaths)
	if err != nil {
		return db.ChainRow{}, fmt.Errorf("encode chain paths: %w", err)
	}
	settings, err := json.Marshal(plan.settings)
	if err != nil {
		return db.ChainRow{}, fmt.Errorf("encode chain settings: %w", err)
	}
	names := make(map[string]string, len(view.Members))
	for _, m := range view.Members {
		names[m.Part] = m.Name
	}
	at := now.UTC()
	row := db.ChainRow{
		ID:              db.NewID(),
		Name:            opts.Name,
		Status:          chainOr(view.Status, string(chain.StatusRunning)),
		Reason:          view.Reason,
		Phase:           chainOr(view.Phase, string(chain.PhaseBuild)),
		Step:            chainOr(view.Step, string(chain.StepBuilding)),
		Plan:            chainIntOr(view.Plan, 1),
		Plans:           chainIntOr(view.Plans, len(planPaths)),
		PlanPathsJSON:   paths,
		Corrections:     view.Corrections,
		SettingsJSON:    settings,
		AwaitingMember:  chainOr(view.AwaitingMember, chain.MemberBuilder),
		AwaitingRound:   chainIntOr(view.AwaitingRound, 1),
		Builder:         names[chain.MemberBuilder],
		Reviewer:        names[chain.MemberReviewer],
		Planner:         names[chain.MemberPlanner],
		Security:        names[chain.MemberSecurity],
		Base:            chainOr(view.Base, plan.base),
		Branch:          "relevo/" + opts.Name,
		Repo:            plan.repo,
		Feature:         opts.Feature,
		Ticket:          plan.ticket,
		Server:          plan.server,
		MasterMindID:    plan.mastermindID,
		PlanStartCommit: view.PlanStartCommit,
		CreatedAt:       at,
		UpdatedAt:       at,
	}
	if len(view.Workflow) > 0 && len(view.State) > 0 {
		row.WorkflowJSON = view.Workflow
		row.StateJSON = view.State
		return row, nil
	}
	leg, err := chainViewLegacy(row, view)
	if err != nil {
		return db.ChainRow{}, err
	}
	def, st, err := workflow.FromLegacy(leg)
	if err != nil {
		return db.ChainRow{}, fmt.Errorf("chain %s: %w", row.Name, err)
	}
	if row.WorkflowJSON, err = json.Marshal(def); err != nil {
		return db.ChainRow{}, fmt.Errorf("chain %s workflow: %w", row.Name, err)
	}
	if row.StateJSON, err = json.Marshal(st); err != nil {
		return db.ChainRow{}, fmt.Errorf("chain %s state: %w", row.Name, err)
	}
	return row, nil
}

func chainMirrorMembers(ctx context.Context, rt Runtime, opts ChainOptions, plan chainServerPlan, view remote.ChainView, ids chainServerIDs) []store.Binding {
	repoRef := captureRepo(ctx, rt, plan.repo)
	out := make([]store.Binding, 0, len(view.Members))
	for _, v := range view.Members {
		out = append(out, chainMirrorMember(opts, plan, v, ids.byActor[chain.FlowActorName(v.Actor)], repoRef))
	}
	return out
}

// chainMirrorMember is one member's mirror binding. The writer carries the
// branch, the base, the check and the branch head; a reader carries no
// branch, since it reads the writer's artifacts on the server.
func chainMirrorMember(opts ChainOptions, plan chainServerPlan, v remote.ChainMemberView, id string, repoRef *store.RepoRef) store.Binding {
	bv := v.View
	kind := ""
	if bv.Candidate != "" {
		if ref, err := candidate.ParseRef(bv.Candidate); err == nil {
			kind = ref.Harness
		}
	}
	shape := chainOr(bv.Shape, store.ShapeWriter)
	writer := shape == store.ShapeWriter
	b := store.Binding{
		Name:             v.Name,
		CWD:              plan.repo,
		Repo:             plan.repo,
		MasterMind:       plan.mastermind,
		MasterMindID:     plan.mastermindID,
		Builder:          store.Endpoint{Mode: store.ModeRemote, Server: plan.server, Kind: kind, AgentName: v.Name},
		BuilderCandidate: bv.Candidate,
		BuilderPinned:    v.Pinned,
		Round:            chainIntOr(bv.Round, 1),
		State:            chainMemberState(bv.State),
		Tier:             bv.Tier,
		Role:             resolve.NormRole(v.Actor),
		Shape:            shape,
		RepoRef:          repoRef,
		Feature:          opts.Feature,
		Ticket:           plan.ticket,
		Link:             remote.Link(bv),
		RecordID:         id,
	}
	if writer {
		b.Branch = "relevo/" + v.Name
		b.Base = plan.base
		b.Gate = plan.settings.Gate
		b.Regate = plan.settings.Regate
		b.Builder.LastShipped = plan.base
		b.Builder.LastKnown = plan.base
	}
	return b
}

// chainMemberState reads a member view's state as the store's, defaulting
// to active when the server named none.
func chainMemberState(state string) store.State {
	s := store.State(state)
	if !store.KnownState(s) {
		return store.StateActive
	}
	return s
}

func chainOr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

func chainIntOr(n, fallback int) int {
	if n == 0 {
		return fallback
	}
	return n
}
