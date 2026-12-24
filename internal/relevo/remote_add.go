package relevo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/housekeep"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/mastermind"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
)

func addRemote(ctx context.Context, rt Runtime, opts AddOptions, rec mastermind.Record, haveRec bool) (result AddResult, err error) {
	input, err := validateRemoteAddInput(ctx, rt, &opts, rec, haveRec)
	if err != nil {
		return AddResult{}, err
	}
	base, err := resolveRemoteBaseIdentity(ctx, rt, opts)
	if err != nil {
		return AddResult{}, err
	}
	feat, err := resolveRemoteCandidateFeatures(ctx, rt, opts, input.subdir, base.first)
	if err != nil {
		return AddResult{}, err
	}
	mastermindEP := recordEndpoint(rec)

	createReq := remote.CreateBindingRequest{
		Name:               opts.Name,
		RepoID:             base.repoID,
		BaseCommit:         input.base,
		Tier:               feat.tier,
		Feature:            opts.Feature,
		Ticket:             opts.Ticket,
		Author:             &remote.GitIdentity{Name: base.authorName, Email: base.authorEmail},
		ClientInstallation: feat.clientInstallation,
		ClientBindingID:    feat.clientBindingID,
		Subdir:             input.subdir,
		Trimpath:           feat.trimpath,
	}
	view, err := rt.Remote.CreateBinding(ctx, opts.Server, createReq)
	if err != nil {
		var httpErr *client.HTTPError
		if errors.As(err, &httpErr) && httpErr.Status == 409 {
			return AddResult{}, fmt.Errorf("binding %s already exists on %s for this client but not here; relevo serve unbind --owner <your label> %s on the server, or choose another name", opts.Name, opts.Server, opts.Name)
		}
		return AddResult{}, err
	}
	// From here on the server will hold a binding this client does not yet.
	// Every later failure unbinds it on the server best-effort before
	// returning the original error, and removes the local branch relevo cut
	// once CreateBranch itself has succeeded.
	branchCreated := false
	defer func() {
		if err == nil {
			return
		}
		if _, unbindErr := rt.Remote.Unbind(ctx, opts.Server, opts.Name, true); unbindErr != nil {
			slog.Warn("unbind after failed add", "server", opts.Server, "name", opts.Name, "err", unbindErr)
			err = fmt.Errorf("%w; server binding %s on %s could not be removed: %w", err, opts.Name, opts.Server, unbindErr)
		}
		if branchCreated {
			if delErr := rt.Git.DeleteBranch(ctx, opts.Repo, input.branch); delErr != nil {
				slog.Warn("delete branch after failed add", "repo", opts.Repo, "branch", input.branch, "err", delErr)
				err = fmt.Errorf("%w; local branch %s could not be removed: %w", err, input.branch, delErr)
			}
		}
	}()
	return createAndMirrorBinding(ctx, rt, opts, input, base, feat, mastermindEP, view, &branchCreated)
}

// remoteAddInput is the validated local half of a remote add: where the round
// runs and which commit the server cuts its worktree from.
type remoteAddInput struct {
	subdir         string
	branch         string
	base           string
	existingBranch bool
}

// localBranchFree runs before the server hears of the name, so a clash leaves no
// archived row there. CreateBranch still refuses a branch cut in between.
func localBranchFree(ctx context.Context, rt Runtime, repo, branch string) error {
	taken, err := rt.Git.BranchExists(ctx, repo, branch)
	if err != nil {
		return fmt.Errorf("branch %s: %w", branch, err)
	}
	if taken {
		return localBranchTaken(branch)
	}
	return nil
}

// localBranchTaken refuses a name whose branch this repository already holds. It
// says which copy blocks, because a served binding's branch also lives in the
// server's repository and the client's copy survives an unbind.
func localBranchTaken(branch string) error {
	return refusal.Classed(git.ErrBranchExists, fmt.Sprintf("branch %s exists in this repository on this machine; delete it or pick another name", branch))
}

// remoteAddBase is the base identity a remote add was resolved to: the repo,
// the author the remote builder commits as, and the candidate this machine
// expects to run first.
type remoteAddBase struct {
	repoID      string
	authorName  string
	authorEmail string
	first       candidate.Candidate
}

// remoteAddFeatures is what the rounds will run with, which the mirror keeps
// until each round sends it, and the link ids the create sends.
type remoteAddFeatures struct {
	tier               string
	role               string
	shape              string
	gate               string
	gateRes            resolve.GateResolution
	regate             int
	trimpath           string
	clientInstallation string
	clientBindingID    string
}

func validateRemoteAddInput(ctx context.Context, rt Runtime, opts *AddOptions, rec mastermind.Record, haveRec bool) (remoteAddInput, error) {
	// The caller's mastermind is a hard precondition here exactly as it is on the
	// local path: a remote binding records the client mastermind's id and
	// session, so without a resolved record there is nothing to record and
	// nothing may be created on the server.
	if !haveRec {
		return remoteAddInput{}, ErrNoMasterMindSession
	}
	opts.MasterMindID = rec.ID

	if opts.CWD != "" {
		// The input is simply wrong, so this is the input boundary's refusal
		// class: the CLI renders it as `refused` (exit 2), never `internal`.
		return remoteAddInput{}, refusal.New("remote builders are add-only: --cwd and --server cannot be combined")
	}
	if rt.Remote == nil {
		return remoteAddInput{}, ErrRemoteUnavailable
	}
	if rt.Git == nil {
		return remoteAddInput{}, ErrGitRequired
	}
	var input remoteAddInput
	// The subdirectory the round runs in, resolved from the caller's own
	// checkout: the worktree the server cuts is at the bare repo's root, so
	// the offset the bind was started under travels on the create and the
	// server's own paths join it in.
	input.subdir = housekeep.ResolveSubdir(ctx, rt.Git, opts.Repo)

	if err := store.NewName(opts.Name); err != nil {
		return remoteAddInput{}, err
	}
	if opts.Feature != "" {
		if err := store.ValidFeature(opts.Feature); err != nil {
			return remoteAddInput{}, err
		}
	}
	if _, err := rt.Store.Load(opts.Name); err == nil {
		return remoteAddInput{}, refusal.BadInputf("binding %q already exists: `relevo unbind %s` to start fresh, or `relevo bind --resume --name %s` to adopt it", opts.Name, opts.Name, opts.Name)
	} else if !errors.Is(err, store.ErrNotFound) {
		return remoteAddInput{}, err
	}

	// 1.5. --branch adopts an existing branch: the same driven-by-live-binding
	// guard and local/origin resolution as Add, and its tip overrides --base.
	// No worktree is made on the client for a remote binding, so there is no
	// CheckoutWorktree here.
	input.branch = "relevo/" + opts.Name
	input.base = opts.Base
	if opts.Branch != "" {
		if opts.Base != "" {
			return remoteAddInput{}, errors.New("--base and --branch are exclusive")
		}
		// Resolved locally before anything below, so the fetch this may run
		// happens before every server call: a refusal or a fetch failure must
		// reach the server never.
		tip, _, err := resolveAdoptedBranch(ctx, rt, opts.Repo, opts.Branch)
		if err != nil {
			return remoteAddInput{}, err
		}
		input.branch = opts.Branch
		input.existingBranch = true
		input.base = tip
	} else {
		if err := localBranchFree(ctx, rt, opts.Repo, input.branch); err != nil {
			return remoteAddInput{}, err
		}
		if input.base == "" {
			var err error
			input.base, err = rt.Git.HeadCommit(ctx, opts.Repo)
			if err != nil {
				return remoteAddInput{}, fmt.Errorf("head commit: %w", err)
			}
		}
		if !remote.Is40Hex(input.base) {
			sha, ok, err := rt.Git.RefSHA(ctx, opts.Repo, input.base)
			if err != nil {
				return remoteAddInput{}, fmt.Errorf("resolve base %s: %w", input.base, err)
			}
			if !ok {
				return remoteAddInput{}, fmt.Errorf("base %q not found", input.base)
			}
			input.base = sha
		}
	}
	return input, nil
}

func resolveRemoteBaseIdentity(ctx context.Context, rt Runtime, opts AddOptions) (remoteAddBase, error) {
	var base remoteAddBase
	root, err := rt.Git.RootCommit(ctx, opts.Repo)
	if err != nil {
		return remoteAddBase{}, fmt.Errorf("root commit: %w", err)
	}
	base.repoID, err = remote.RepoID(root)
	if err != nil {
		return remoteAddBase{}, fmt.Errorf("repo id: %w", err)
	}

	// 3.5. name, email := rt.Git.Identity(opts.Repo): the identity the remote
	// builder commits as. Resolved here, before the candidate check
	// and before anything that touches the server, so a missing identity
	// refuses with no binding on the server, no local binding and no branch.
	base.authorName, base.authorEmail, err = rt.Git.Identity(ctx, opts.Repo)
	if err != nil {
		return remoteAddBase{}, fmt.Errorf("git identity for %s: %w", opts.Repo, err)
	}
	if base.authorName == "" || base.authorEmail == "" {
		return remoteAddBase{}, fmt.Errorf("%w for %s: a remote builder commits as you; set git config user.name and git config user.email (in the repo or --global)", remote.ErrNoGitIdentity, opts.Repo)
	}

	base.first, err = firstSent(rt, opts)
	if err != nil {
		return remoteAddBase{}, err
	}
	return base, nil
}

// firstSent is the candidate a round of opts' actor sends first: the named one,
// else the first of the actor's list that is on. Which one runs is decided on the
// server at each round, so a gate on this machine does not matter here.
func firstSent(rt Runtime, opts AddOptions) (candidate.Candidate, error) {
	role := store.Binding{Role: resolve.NormRole(opts.Role)}.WriterRole()
	res, err := resolve.ResolveRole(rt.RoleRegistry(), rt.Candidates, nil, opts.Candidate, role)
	if err == nil {
		return res.Candidate, nil
	}
	if opts.Candidate != "" {
		return candidate.Candidate{}, fmt.Errorf("%w %s: %w", ErrBadBuilder, opts.Candidate, err)
	}
	return candidate.Candidate{}, err
}

func resolveRemoteCandidateFeatures(ctx context.Context, rt Runtime, opts AddOptions, subdir string, first candidate.Candidate) (remoteAddFeatures, error) {
	var feat remoteAddFeatures
	// 4.5. feature probe: a requested --tier, label or custom --actor requires
	// the server to advertise the matching feature before any binding is
	// created there, and the link requires FeatureOrigin. One WhoAmI answers
	// all of them, and the add makes exactly one probe.
	if opts.Tier != "" {
		t, err := harness.ParseTier(opts.Tier)
		if err != nil {
			return remoteAddFeatures{}, err
		}
		if err := resolve.CheckTierCap(t, rt.Policy, opts.AllowYolo); err != nil {
			return remoteAddFeatures{}, err
		}
		feat.tier = string(t)
	}
	feat.role = resolve.NormRole(opts.Role)
	writer := store.Binding{Role: feat.role}.WriterRole()
	var err error
	if feat.shape, err = resolve.ActorShape(rt.RoleRegistry(), feat.role); err != nil {
		return remoteAddFeatures{}, err
	}
	if feat.tier == "" {
		feat.tier = string(resolve.ResolveTier("", first, rt.RoleRegistry(), writer))
	}
	who, err := rt.Remote.WhoAmI(ctx, opts.Server)
	if err != nil {
		return remoteAddFeatures{}, err
	}
	if opts.Tier != "" && !slices.Contains(who.Features, remote.FeatureTier) {
		return remoteAddFeatures{}, fmt.Errorf("%w: server %s does not carry a permission tier (pre-tier server); upgrade it or drop --tier", ErrServerPreTier, opts.Server)
	}
	// A server that does not advertise labels would save the binding
	// without them, so a client that sets one refuses -- before any branch,
	// worktree or create call.
	if (opts.Feature != "" || opts.Ticket != "") && !slices.Contains(who.Features, remote.FeatureLabels) {
		return remoteAddFeatures{}, fmt.Errorf("%w: server %s does not carry binding labels (pre-labels server); upgrade it or drop --feature/--ticket", ErrServerPreTier, opts.Server)
	}
	// The same negative applies to a subdirectory the server would silently
	// drop: bind's round would run at the bare repo's root, not where the
	// mastermind's shell was. An empty prefix needs no feature, so a
	// root-started bind meets a pre-subdir server unchanged.
	if subdir != "" && !slices.Contains(who.Features, remote.FeatureSubdir) {
		return remoteAddFeatures{}, fmt.Errorf("%w: server %s does not carry binding subdirectories (pre-subdir server); upgrade it or bind at the repository root", ErrServerPreTier, opts.Server)
	}
	if !slices.Contains(who.Features, remote.FeatureRoundSettings) {
		return remoteAddFeatures{}, NoRoundSettingsError(opts.Server)
	}

	// A 409 means the server already has this binding for this client with no
	// local counterpart here; only `relevo serve unbind` on the server can
	// clear that, since a local `relevo bind --resume` has nothing to resume.
	// The two ids the link needs: this client's installation, and a record id
	// minted here so both sides know the client's row from the start. They
	// travel only to a server that advertises FeatureOrigin, which stores them
	// as its row's link; the fields are empty otherwise and the wire omits
	// them, so a server without the feature sees a request it understands.
	if slices.Contains(who.Features, remote.FeatureOrigin) {
		inst, err := installation.Load(rt.Store.Root())
		if err != nil {
			return remoteAddFeatures{}, err
		}
		feat.clientInstallation = inst.ID
		feat.clientBindingID = db.NewID()
	}

	// The gate resolves exactly as the local path does: with the client's
	// policy, the actor's role and the repository's own settings, read on the
	// client for the tree the branch is cut from. It is stored on the mirror and
	// sent with every round.
	repoSet, err := RepoSettingsFor(ctx, rt, opts.Repo)
	if err != nil {
		return remoteAddFeatures{}, err
	}
	feat.gateRes = resolveGateFor(opts.Gate, opts.NoGate, rt.Policy, resolve.RoleChecks(rt.RoleRegistry(), writer), repoSet)
	feat.gate = feat.gateRes.Command
	if feat.shape == store.ShapeReader {
		// A reader round has no check and nothing to repair.
		if opts.Gate != "" {
			return remoteAddFeatures{}, refusal.BadInputf("--gate: a reader round has no check")
		}
		feat.gate = ""
	} else {
		feat.regate = ResolveRegate(opts.Regate, rt.Policy)
	}
	feat.trimpath = repoSet.Trimpath
	return feat, nil
}

func createAndMirrorBinding(ctx context.Context, rt Runtime, opts AddOptions, input remoteAddInput, base remoteAddBase, feat remoteAddFeatures, mastermindEP store.Endpoint, view remote.BindingView, branchCreated *bool) (AddResult, error) {
	// The branch is cut after the server agreed, so a refused create leaves no branch.
	// In --branch mode the branch already exists and relevo did not create it:
	// there is nothing to create, and branchCreated stays false so the
	// deferred cleanup above never deletes a branch relevo did not make.
	if !input.existingBranch {
		if err := rt.Git.CreateBranch(ctx, opts.Repo, input.branch, input.base); err != nil {
			if errors.Is(err, git.ErrBranchExists) {
				return AddResult{}, localBranchTaken(input.branch)
			}
			return AddResult{}, err
		}
		*branchCreated = true
	}

	b := store.Binding{
		Name:   opts.Name,
		CWD:    opts.Repo,
		Repo:   opts.Repo,
		Branch: input.branch,
		Base:   input.base,
		// ExistingBranch records that relevo adopted a branch it did not
		// create, so nothing here will ever delete it.
		ExistingBranch: input.existingBranch,
		MasterMind:     mastermindEP,
		MasterMindID:   opts.MasterMindID,
		Builder: store.Endpoint{
			Mode:      store.ModeRemote,
			Server:    opts.Server,
			Kind:      base.first.Harness,
			AgentName: opts.Name,
		},
		BuilderCandidate: base.first.Ref().String(),
		BuilderPinned:    opts.Candidate != "",
		Round:            1,
		State:            store.StateActive,
		// What every round of this binding sends, so a later round runs with
		// the tier, check, repairs and actor it was bound with.
		Tier:   feat.tier,
		Gate:   feat.gate,
		Regate: feat.regate,
		Role:   feat.role,
		Shape:  feat.shape,
		// rt.Git is guaranteed non-nil here (checked at the top of
		// addRemote), and opts.Repo is the client's local checkout the
		// branch and bundle are cut from -- the same "parent repo" concept
		// captureRepo uses for the local Add path.
		RepoRef: captureRepo(ctx, rt, opts.Repo),
		Feature: opts.Feature,
		Ticket:  opts.Ticket,
		// The server's copy of this binding: its installation and its record
		// id, as the create view reported them. A server that does not
		// advertise FeatureOrigin sends neither, and the link is then nil.
		Link: remote.Link(view),
		// RecordID is the id minted above: the server was told the same id, so
		// the client copy the server recorded is this row.
		RecordID: feat.clientBindingID,
	}
	res := resolve.Resolution{Candidate: base.first, How: resolve.HowExplicit, Placement: opts.Placement, Gate: feat.gateRes}

	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		if err := tx.Save(b); err != nil {
			return err
		}
		return tx.AppendLog(b.Name, RemotePickEntry(rt.Now(), opts.Server, b.BuilderCandidate, opts.Candidate != "", 1, opts.Placement))
	}); err != nil {
		return AddResult{}, fmt.Errorf("save remote binding: %w", err)
	}

	if stored, err := rt.Store.Load(b.Name); err == nil {
		b = stored
	}

	return AddResult{Binding: b, Branch: input.branch, Base: input.base, Resolution: res}, nil
}

// RemotePickEntry is addRemote's and sendRemote's pick log entry: the same
// shape pickEntry writes (DirToMasterMind, KindPick, Confirmed) but naming the
// server and whether the mastermind named the token or the server took it in
// the order it was sent -- ExplainResolution's "explicit, policy bypassed"
// wording assumes a local resolveCandidate call, so it would misdescribe that
// pick. round is the round the pick is filed under: 1 for a fresh binding, the
// sent round for a `relevo send --candidate`. A placement appends its own
// clause; a zero one leaves the sentence byte-identical.
func RemotePickEntry(now time.Time, server, token string, explicit bool, round int, placement resolve.PlacementResolution) store.LogEntry {
	how := "in the actor's order"
	if explicit {
		how = "explicit"
	}
	return store.LogEntry{
		TS: now.UTC(), Round: round, Direction: store.DirToMasterMind,
		Kind: store.KindPick, Confirmed: true,
		Note: fmt.Sprintf("picked %s on %s: %s", token, server, how) + resolve.PlacementClause(placement),
	}
}
