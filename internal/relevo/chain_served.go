package relevo

import (
	"context"
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
	relevoview "github.com/fuad-daoud/relevo/internal/view"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// ServedChainRequest is what a server needs to create and drive a tenant's
// chain: the validated wire values, plus the server's own facts -- owner, bare
// repo, committing author, and client link ids. Every field is set by the HTTP
// layer before ServedChainPreflight reads it; nothing here is an option the
// server resolves.
type ServedChainRequest struct {
	// Name is the chain's name, and its builder member's.
	Name string
	// Plans are the plan texts, in order; at least one.
	Plans []string
	// Settings is what every actor the chain can reach runs with, as the client
	// sent it. Nothing about a round comes from this server's own config.
	Settings remote.ChainRoundSettings
	// Named are the actors of Settings whose first candidate a person named: it
	// runs although a gate covers it, and no round's send re-picks it.
	Named []string
	// Feature and Ticket label every member, exactly as on a served create.
	Feature string
	Ticket  string
	// Subdir is the inside-the-repository offset the rounds run at, resolved on
	// the client before the create; the server joins it into every member's
	// round directory.
	Subdir string
	// Trimpath is the client's effective trimpath: "" reads trimmed, and only
	// "off" opts out. It rides beside Subdir so every member's rounds read the
	// same value.
	Trimpath string
	// Owner is the enrolled client that asked for the chain.
	Owner string
	// Bare is the owner's bare repo the builder's worktree is cut from.
	Bare string
	// RepoID is the repo id the client resolved, kept on the members' Serve
	// facts so the client can match its copy.
	RepoID string
	// Base is the starting commit.
	Base string
	// AuthorName and AuthorEmail are the client's git identity, which every
	// started builder commits as.
	AuthorName  string
	AuthorEmail string
	// Workflow is the definition the client resolved, its params filled in.
	Workflow []byte
	// ClientInstallation and ClientActorIDs are the client's link facts, the ids
	// keyed by actor name, written onto each member as its Link.
	ClientInstallation string
	ClientActorIDs     map[string]string
}

// servedPick is one member's resolved launch: the candidate token of its
// actor's settings, its harness kind, this host's login for it, and the resolved
// tier. pinned marks a token the owner named, so no round's send re-picks it at
// a window edge.
type servedPick struct {
	token   string
	kind    string
	account string
	tier    string
	pinned  bool
}

// servedFacts is what every served member's binding mirrors: the builder's
// served facts a member is created beside. A reader shares the builder's
// worktree and carries no worktree, branch, or gate of its own.
type servedFacts struct {
	owner        string
	repoID       string
	worktree     string
	bare         string
	base         string
	feature      string
	ticket       string
	subdir       string
	trimpath     string
	authorName   string
	authorEmail  string
	installation string
	clientIDs    map[string]string
	plans        int
	settings     chain.Settings
	now          time.Time
}

// ServedChainPlan is everything a served chain's read-only preflight
// resolved: request, the workflow it was sent with, the settings its params
// give, members, and each member's pick. Nothing exists yet, so a refusal
// has nothing to undo.
type ServedChainPlan struct {
	req      ServedChainRequest
	def      workflow.Definition
	settings chain.Settings
	members  []chainMember
	picks    map[string]servedPick
}

// ServedChainPreflight runs every check a served chain's create can make before
// anything exists, all read-only: the name, the posted workflow, which has to be
// a shipped one, the member names, and each member's candidate and tier. Actors,
// candidates and agents are the ones sent; only the gates, the logins and the
// highest tier are this host's. The placement list is ignored: the chain runs
// here.
func ServedChainPreflight(rt Runtime, req ServedChainRequest) (ServedChainPlan, error) {
	if err := store.ValidName(req.Name); err != nil {
		return ServedChainPlan{}, refusal.New("%s", err)
	}
	def, err := workflow.Parse(req.Workflow)
	if err != nil {
		return ServedChainPlan{}, refusal.New("%s", err)
	}
	if !workflow.IsShipped(def) {
		return ServedChainPlan{}, chainUnknownWorkflow(def.Name)
	}
	if why := workflow.CannotRun(req.Workflow); why != "" {
		return ServedChainPlan{}, refusal.New("%s", why)
	}
	if err := checkRoundsCover(def, req.Settings); err != nil {
		return ServedChainPlan{}, err
	}
	if rt, err = rt.withChainRounds(req.Settings); err != nil {
		return ServedChainPlan{}, err
	}
	if err := chainRefuseReaderBuilder(def, rt.RoleRegistry().WorkflowActors()); err != nil {
		return ServedChainPlan{}, err
	}
	given := workflow.Given{Plans: len(req.Plans) > 0}
	if err := chainValidateSent(rt, def, given); err != nil {
		return ServedChainPlan{}, err
	}
	// After the checks that name a step, whose words say more.
	if !workflow.IsAsShipped(def) {
		return ServedChainPlan{}, refusal.New("workflow %q is not the one this server has; upgrade the older relevo, the server's or the one that sends the chain", def.Name)
	}
	members, err := chainNewMembers(rt, req.Name, def)
	if err != nil {
		return ServedChainPlan{}, err
	}
	pins, err := chainNamedPins(req.Name, members, req.Settings, req.Named)
	if err != nil {
		return ServedChainPlan{}, err
	}
	picks := make(map[string]servedPick, len(members))
	for _, m := range members {
		pick, err := servedActorPick(rt, m.actor, pins[m.part])
		if err != nil {
			return ServedChainPlan{}, err
		}
		picks[m.part] = pick
	}
	return ServedChainPlan{req: req, def: def, settings: chainSettingsOfParams(def), members: members, picks: picks}, nil
}

// ServedChainCreate creates the chain a preflight resolved, all-or-none
// through the row: every member in the served shape, the chain row with the
// workflow it was sent with, the settings of its params and the engine's start
// state, the plans copied into the chain's own directory, then the start
// actions, so plan 1 is queued for the server's admit. worktree is the
// builder's served worktree, already cut from the base bundle by the caller.
//
// A failing transaction leaves neither the chain row nor any member. After it
// there is no error: a chain whose start failed is halted, as a local one is.
func ServedChainCreate(ctx context.Context, rt Runtime, plan ServedChainPlan, worktree string) (ChainResult, error) {
	req := plan.req
	name := req.Name
	facts := servedFacts{
		owner: req.Owner, repoID: req.RepoID, worktree: worktree, bare: req.Bare,
		base: req.Base, feature: req.Feature, ticket: req.Ticket, subdir: req.Subdir,
		trimpath:   req.Trimpath,
		authorName: req.AuthorName, authorEmail: req.AuthorEmail,
		installation: req.ClientInstallation, clientIDs: req.ClientActorIDs,
		plans: len(req.Plans), settings: plan.settings,
		now: rt.Now().UTC(),
	}
	built := make([]store.Binding, 0, len(plan.members))
	for _, m := range plan.members {
		built = append(built, servedChainMember(m, plan.picks[m.part], facts))
	}
	planPaths := make([]string, len(req.Plans))
	for i := range req.Plans {
		planPaths[i] = rt.Store.ChainPlanPath(name, i+1)
	}
	base := chainBase{
		cwd: worktree, repo: req.Bare, worktree: worktree, branch: "relevo/" + name,
		commit: req.Base, feature: req.Feature, ticket: req.Ticket,
	}
	opts := ChainOptions{Name: name, Feature: req.Feature, Ticket: req.Ticket}
	row, err := chainRow(opts, plan.settings, req.Settings, plan.members, base, planPaths, rt.Now())
	if err != nil {
		return ChainResult{}, err
	}
	// The store's own scope stamps the chain row, as prepareSave stamps every
	// member binding: a shared store scopes every read to its owner, so an
	// ownerless row is invisible to its own chain's reads.
	row.Owner = rt.Store.Owner()
	row, err = servedChainEngineCreate(ctx, rt, plan, row, built, planPaths)
	if err != nil {
		return ChainResult{}, err
	}

	// The chain is saved, so an error would have the caller take its worktree away.
	stored, _ := chainStoredMembers(rt, plan.members)
	return ChainResult{Chain: row, Members: stored, Plans: len(planPaths), Check: chain.BuilderCheck(stored, name)}, nil
}

// servedChainMember is one chain member's binding in the served shape. The
// builder mirrors buildServedBinding's literal: served worktree and branch, a
// headless endpoint, Serve facts, and link. A reader shares the builder's tree
// and carries no worktree or branch. Neither has a gate: the chain's check is a
// step of its workflow, and a gate here would run it a second time.
func servedChainMember(m chainMember, pick servedPick, f servedFacts) store.Binding {
	now := f.now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	b := store.Binding{
		Name:             m.name,
		Owner:            f.owner,
		CWD:              f.worktree,
		Subdir:           f.subdir,
		Repo:             f.bare,
		Base:             f.base,
		Builder:          store.Endpoint{Kind: pick.kind, Mode: store.ModeHeadless, AgentName: m.name},
		BuilderCandidate: pick.token,
		BuilderAccount:   pick.account,
		BuilderPinned:    pick.pinned,
		Link:             servedMemberLink(m.actor, f.installation, f.clientIDs),
		Tier:             pick.tier,
		Role:             resolve.NormRole(m.actor),
		Shape:            m.shape,
		Round:            1,
		State:            store.StateActive,
		Feature:          f.feature,
		Ticket:           f.ticket,
		Serve: &store.ServeFacts{
			RepoID:      f.repoID,
			BareRepo:    f.bare,
			LastSeen:    now,
			AuthorName:  f.authorName,
			AuthorEmail: f.authorEmail,
			Trimpath:    f.trimpath,
		},
	}
	if m.writer {
		b.Worktree = f.worktree
		b.Branch = "relevo/" + m.name
	}
	b.RoundCap = chainMemberRoundCap(m.part, f.plans, f.settings)
	return b
}

// servedMemberLink is the link a served member carries: nil when the client
// sent neither installation nor id for the member key, as servedLink leaves a
// lone served binding nil.
func servedMemberLink(key, installation string, ids map[string]string) *store.RemoteLink {
	id := ""
	if ids != nil {
		id = ids[key]
	}
	if installation == "" && id == "" {
		return nil
	}
	return &store.RemoteLink{Installation: installation, ID: id}
}

// servedActorPick resolves one member's candidate, login and tier from rt, which
// runs with the chain's own settings. An explicit pin resolves exactly as a bind
// with --candidate does, and an empty pin takes the first candidate of the
// actor's list that can run here. A gating refusal, or a pin no candidate
// serves, returns as this pick's error, propagated as the create's refusal, as
// the local start answers with chainResolveActors' error: an explicit pin is
// never swapped for the default pick.
func servedActorPick(rt Runtime, actor, pin string) (servedPick, error) {
	member := store.Binding{Role: resolve.NormRole(actor)}
	role := member.WriterRole()
	own := rt.forRound(member)
	res, err := resolve.ResolveRole(own.RoleRegistry(), own.Candidates, availability.Gates(AvailabilityDeps(own)), pin, role, resolve.PickFor(ResolveDeps(own)))
	if err != nil {
		return servedPick{}, err
	}
	token, kind := res.Token(), res.Candidate.Harness
	tier, err := ResolveServedTierFor(own, role, token, "")
	if err != nil {
		return servedPick{}, err
	}
	if tier, err = RenderServedTier(own, role, token, kind, tier); err != nil {
		return servedPick{}, err
	}
	// A reader's harness may know no tier between reading and everything. Its
	// round would be refused at its launch, late in the chain.
	if err := resolve.CheckTierCap(tier, own.Policy, false); err != nil {
		return servedPick{}, fmt.Errorf("actor %s on %s: %w", role, token, err)
	}
	return servedPick{token: token, kind: kind, account: res.Account, tier: string(tier), pinned: pin != ""}, nil
}

// chainSettingsToWire is a chain's settings as its view shows them:
// internal/remote does not import internal/chain, so the two are converted at
// this edge.
func chainSettingsToWire(s chain.Settings) remote.ChainSettings {
	return remote.ChainSettings{
		MaxCorrections: s.MaxCorrections,
		ReviewerActor:  s.ReviewerActor,
		PlannerActor:   s.PlannerActor,
		SecurityActor:  s.SecurityActor,
		Security:       s.Security,
		Gate:           s.Gate,
		Regate:         s.Regate,
	}
}

// chainServedCarrier reports whether a chain's end delivery must be skipped:
// a served member's MasterMind is on the client, which queues the delivery
// itself after its pull, so the server queues nothing.
func chainServedCarrier(b store.Binding) bool {
	return b.Owner != ""
}

// ServedChainView is a chain's wire representation on the server: its row,
// each member's binding view plus the closed rounds that the client has not
// confirmed, the trace, and the security findings. recordID
// resolves a member's server binding id and installation is this
// server's own id, both exactly as ServedView takes them.
func ServedChainView(rt Runtime, name string, recordID func(string) string, installation string) (remote.ChainView, error) {
	c, view, err := servedChainViewHeader(rt, name)
	if err != nil {
		return remote.ChainView{}, err
	}
	if view, err = servedChainViewMembers(rt, c, view, recordID, installation); err != nil {
		return remote.ChainView{}, err
	}
	return servedChainViewTrace(rt, name, c, view)
}

// servedChainViewHeader loads the chain and projects its header: the row's
// columns with a workflow chain's engine state projected onto the legacy
// position, read-only.
func servedChainViewHeader(rt Runtime, name string) (db.ChainRow, remote.ChainView, error) {
	c, err := rt.Store.Chain(name)
	if err != nil {
		return db.ChainRow{}, remote.ChainView{}, err
	}
	set, err := chainSettingsOf(c)
	if err != nil {
		return db.ChainRow{}, remote.ChainView{}, err
	}
	view := remote.ChainView{
		Name:            c.Name,
		Status:          c.Status,
		Reason:          c.Reason,
		Phase:           c.Phase,
		Step:            c.Step,
		Plan:            c.Plan,
		Plans:           c.Plans,
		Corrections:     c.Corrections,
		AwaitingMember:  c.AwaitingMember,
		AwaitingRound:   c.AwaitingRound,
		Base:            c.Base,
		Branch:          c.Branch,
		Feature:         c.Feature,
		Ticket:          c.Ticket,
		PlanStartCommit: c.PlanStartCommit,
		Settings:        chainSettingsToWire(set),
	}
	// A workflow chain's position is its engine state, so the view projects
	// the state onto the legacy columns rather than the row's saved copy.
	if len(c.WorkflowJSON) > 0 {
		def, derr := chain.WorkflowDef(c)
		if derr != nil {
			return db.ChainRow{}, remote.ChainView{}, derr
		}
		st, serr := chain.WorkflowState(c)
		if serr != nil {
			return db.ChainRow{}, remote.ChainView{}, serr
		}
		f := workflow.LegacyView(def, st)
		view.Phase, view.Step = f.Phase, f.Step
		view.Plan, view.Plans, view.Corrections = f.Plan, f.Plans, f.Corrections
		if view.Plans < 1 {
			view.Plan, view.Plans = 1, 1
		}
	}
	if len(c.WorkflowJSON) > 0 {
		view.Workflow = c.WorkflowJSON
	}
	if len(c.StateJSON) > 0 {
		view.State = c.StateJSON
	}
	return c, view, nil
}

// servedChainViewMembers appends each member's binding view with its closed
// rounds that the client has not confirmed, read-only.
func servedChainViewMembers(rt Runtime, c db.ChainRow, view remote.ChainView, recordID func(string) string, installation string) (remote.ChainView, error) {
	for _, member := range relevoview.MembersOf(c) {
		b, err := rt.Store.Load(member)
		if err != nil {
			return remote.ChainView{}, err
		}
		entries, err := rt.Store.ReadLog(member)
		if err != nil {
			return remote.ChainView{}, err
		}
		mv := remote.ChainMemberView{
			Part:  chain.PartOf(c, member),
			Name:  member,
			Actor: b.Role,
			View:  ServedView(b, entries, recordID(member), installation),
			// The server alone knows when a limit moved the member off its pin.
			Pinned: b.BuilderPinned,
		}
		if b.Link != nil {
			mv.ClientBindingID = b.Link.ID
		}
		if b.Serve != nil {
			for n := b.Serve.ConfirmedRound + 1; n <= b.Serve.ClosedRound; n++ {
				f := servedRoundFacts(entries, n)
				// The server keeps the dirty commit of its last closed round
				// only; an older round ships "" rather than that commit.
				if n == b.Serve.ClosedRound {
					f.DirtyCommit = b.Serve.DirtyCommit
				}
				mv.Rounds = append(mv.Rounds, f)
			}
		}
		view.Members = append(view.Members, mv)
	}
	return view, nil
}

// servedChainViewTrace appends the chain's trace and security findings,
// read-only.
func servedChainViewTrace(rt Runtime, name string, c db.ChainRow, view remote.ChainView) (remote.ChainView, error) {
	events, err := rt.Store.ChainEvents(name)
	if err != nil {
		return remote.ChainView{}, err
	}
	for _, e := range events {
		view.Trace = append(view.Trace, remote.ChainEventView{
			Seq: e.Seq, TS: e.TS, Phase: e.Phase, Step: e.Step, Member: e.Member,
			Round: e.Round, Plan: e.Plan, Event: e.Event, Action: e.Action, Reason: e.Reason,
		})
	}
	view.Findings = relevoview.FindingsOfState(c)
	return view, nil
}
