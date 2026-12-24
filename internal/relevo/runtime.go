// Package relevo implements the handoff policy: which text moves between a
// mastermind and a builder, when, and when to stop. It holds no intelligence --
// every judgement stays with the mastermind agent.
package relevo

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/capture"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/consult"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/delivery"
	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/mastermind"
	"github.com/fuad-daoud/relevo/internal/pathscope"
	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/release"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/usage"
)

// Git is the slice of the git CLI relevo needs. *git.Client satisfies it.
type Git interface {
	SnapshotTree(ctx context.Context, dir string) (string, error)
	// MaterializeTree writes tree into dir's working files without committing,
	// leaving every difference unstaged and files outside HEAD untracked.
	MaterializeTree(ctx context.Context, dir, tree string) error
	DiffTrees(ctx context.Context, dir, from, to string) (git.Diff, error)
	// ChangedFiles lists the paths that differ between two trees with their
	// status, modes and blob ids, for the scope check.
	ChangedFiles(ctx context.Context, dir, from, to string) ([]pathscope.Change, error)
	// ReadBlob reads one blob's contents by object id, for the scope check's
	// comment judge.
	ReadBlob(ctx context.Context, dir, oid string) ([]byte, error)
	// DiffWorktreeStat compares tree against dir's current working tree and
	// returns just the stat, no patch: the live "+N/-M in F" a status
	// row shows while a round is open, cheaper than DiffTrees because it
	// never reads the patch body.
	DiffWorktreeStat(ctx context.Context, dir, tree string) (git.Stat, error)
	HeadCommit(ctx context.Context, dir string) (string, error)
	// TreeFingerprint hashes dir's HEAD and porcelain status into one short
	// string that changes when the tree does. It never reads a diff or
	// writes a snapshot, so a binding's progress sample is cheap.
	TreeFingerprint(ctx context.Context, dir string) (string, error)
	RevListCount(ctx context.Context, dir, from, to string) (int, error)
	// RevList returns the commits of from..to, oldest first; an empty from names to
	// alone.
	RevList(ctx context.Context, dir, from, to string) ([]string, error)
	BranchExists(ctx context.Context, dir, branch string) (bool, error)
	CreateBranch(ctx context.Context, dir, branch, commit string) error
	// CreateTrackingBranch is the existing-branch form of creation: add --branch
	// uses it when only origin/<name> exists, before CheckoutWorktree.
	CreateTrackingBranch(ctx context.Context, dir, branch, upstream string) error
	Remotes(ctx context.Context, dir string) ([]string, error)
	DeleteBranch(ctx context.Context, dir, branch string) error
	AddWorktree(ctx context.Context, dir, path, branch, commit string) error
	// AddDetachedWorktree is AddWorktree without a branch: a throwaway tree
	// at commit with a detached HEAD.
	AddDetachedWorktree(ctx context.Context, dir, path, commit string) error
	// CheckoutWorktree is the existing-branch form of git worktree add; AddWorktree creates the branch, this one checks it out.
	CheckoutWorktree(ctx context.Context, dir, path, branch string) error
	RemoveWorktree(ctx context.Context, dir, path string, force bool) error
	Dirty(ctx context.Context, dir string) (bool, error)
	RefSHA(ctx context.Context, dir, ref string) (string, bool, error)
	// BlobAt resolves path at ref to its blob id; ok is false when ref has no
	// such regular file.
	BlobAt(ctx context.Context, dir, ref, path string) (oid string, ok bool, err error)
	// ShowPrefix reports dir's path relative to its repository's root, as
	// `rev-parse --show-prefix`; empty at the root. housekeep.ResolveSubdir's one call
	// site: it is what a bind started below the root tells its round apart
	// with.
	ShowPrefix(ctx context.Context, dir string) (string, error)
	// DirAt reports whether ref names a directory at path; ok is false when
	// the entry there is a file or there is no entry at all, so a bind can
	// refuse a subdirectory the base commit does not have.
	DirAt(ctx context.Context, dir, ref, path string) (bool, error)
	UpdateRef(ctx context.Context, dir, ref, newSHA, oldSHA string) error
	// DeleteRef removes ref; a missing ref is success, so the server's
	// settled-binding cleanup deletes the refs it listed without racing.
	DeleteRef(ctx context.Context, dir, ref string) error
	// ListRefs returns every ref in dir beginning with prefix, the server
	// cleanup's worklist of a binding's refs/relevo/<name>/* refs.
	ListRefs(ctx context.Context, dir, prefix string) ([]string, error)
	// RefOnRemote is the ref cleanup's safety check (nothing unpushed is deleted).
	RefOnRemote(ctx context.Context, dir, ref string) (bool, error)
	CommitTree(ctx context.Context, dir, tree, parent, message string) (string, error)
	// InitBare initializes a bare repository at path; an existing bare repo is
	// left as it is.
	InitBare(ctx context.Context, path string) error // CommitAll stages the whole working tree (git add -A) and commits it
	// with relevo's fixed identity, returning the new HEAD sha, or ("", nil)
	// when there was nothing to commit.
	CommitAll(ctx context.Context, dir, message string) (string, error)
	MergeFF(ctx context.Context, dir, ref string) error
	RootCommit(ctx context.Context, dir string) (string, error)
	// ListTags maps each of dir's tags (short name) to the commit it points
	// at, annotated tags peeled.
	ListTags(ctx context.Context, dir string) (map[string]string, error)
	// RepoFacts reports dir's repository identity -- origin remote URL
	// (raw, unnormalised) and the main worktree's absolute .git directory --
	// for captureRepo, the caller.
	RepoFacts(ctx context.Context, dir string) (originURL, commonDir string, err error)
	// Identity reports dir's effective git identity -- the user.name and
	// user.email `git config --get` resolves, global and system config
	// included -- so a remote builder can commit as the client. An
	// unset key is ("", nil), not an error.
	Identity(ctx context.Context, dir string) (name, email string, err error)
	// CurrentBranch names the branch dir has checked out, or "" when HEAD
	// is detached. add records it as a binding's BaseRef, the branch
	// `relevo land` rebases onto.
	CurrentBranch(ctx context.Context, dir string) (string, error)
	// Fetch fetches ref from remote, so origin/<ref> resolves afterwards.
	Fetch(ctx context.Context, dir, remote, ref string) error
	// Rebase rewrites dir's branch onto onto. On a conflict it returns the
	// unmerged paths and aborts the rebase, leaving the worktree as it was.
	Rebase(ctx context.Context, dir, onto string) ([]string, error)
	// Merge integrates ref into dir's branch without rewriting it (--merge's
	// escape hatch). On a conflict it returns the unmerged paths and aborts
	// the merge, leaving the worktree as it was.
	Merge(ctx context.Context, dir, ref string) ([]string, error)
	// RemoteBranchExists reports whether remote already has branch.
	RemoteBranchExists(ctx context.Context, dir, remote, branch string) (bool, error)
}

// Runtime carries relevo's dependencies explicitly, so every command and the
// daemon can be driven by a fake in tests.
type Runtime struct {
	Git Git
	// SkillExists reports whether a skill file is on disk; nil means os.Stat.
	SkillExists func(string) bool
	// Runner starts and stops headless builder processes. Nil means no headless
	// path can run, and reports ErrRunnerUnavailable.
	Runner spawn.Runner
	// CPUTicks reads a builder process tree's CPU; nil reads /proc.
	CPUTicks   func(pid int) (uint64, bool)
	Store      *store.Store
	Candidates *candidate.Set

	// TmpRoot is the state directory this runtime's rounds and checks create
	// their per-process entries under, through the store's tmp-entry helpers.
	// Empty means no per-process dirs, as in most tests.
	TmpRoot string

	// DiskFree reads the free bytes under a path for the disk preflight; nil
	// reads the filesystem.
	DiskFree func(path string) (uint64, error)

	// Accounts is the configured login pool: the logins a pick may draw a
	// round from. Empty means a pick records no account and nothing else changes.
	Accounts account.Set

	// OpencodeAuth is the install-global opencode credential row: reading
	// which login is active and flipping it. Nil means this host has no
	// opencode seam, so no flip is attempted.
	OpencodeAuth OpencodeAuth

	// Gates is where the availability ledger and its history live. A nil Gates
	// means no gates store is configured -- gates read as empty, and every write
	// is dropped with an error.
	Gates availability.GateStore

	// GatesLocal is the host's own ledger, set only on the server's runtimes
	// beside a Gates that is the server's. When it is set, AvailabilityDeps binds
	// Deps.Gates to the union of the two (gateunion.go), so both steer served
	// picks and switches exactly as they steer local ones. Reading the union
	// never double-counts a subject live in both, and a served write lands in the
	// server's, never in the host's own.
	GatesLocal availability.GateStore

	// InFlight counts the live rounds per candidate token across every binding
	// the resolver knows, leaving out the binding named by its argument. Nil
	// means a walk over Store.
	InFlight func(except string) map[string]int

	// DB is relevo's sqlite database. Nil means no database, so every call site
	// must treat nil the same as a machine with no db.
	DB *db.DB

	// History is where the limit and latency histories are read, and the latency
	// samples written, when a database is open.
	//
	// It is separate from DB because the two answer different questions: History
	// is needed by every surface that renders a gate or a latency figure, so a
	// runtime with no DB still has one. historyDB resolves the pair for
	// AvailabilityDeps, so a caller that sets either alone still gets the rows.
	History *db.DB

	// Config is the database-backed config store newRuntime imports into and
	// loads from. It is nil
	// only for a runtime built by newRuntimePeek, which opens no database.
	Config *config.Store

	// Policy is ~/.config/relevo/policy.json: the mastermind's candidate order
	// per role. The zero value means nothing is ordered, which reads as a
	// machine with no policy file.
	Policy policy.Policy

	// Registry is the roles registry: roles.json merged over the built-ins,
	// or the legacy derivation. nil means "derive the legacy registry from
	// Candidates and Policy on demand".
	Registry *roles.Registry

	// ConfigWarnings collects the unknown-key and skipped-candidate warnings
	// the last config load produced (candidates.json then policy.json). They
	// never fail a command: `relevo doctor` renders them in a `config` row and
	// the daemon logs each once.
	ConfigWarnings []string

	// ForRound is this runtime narrowed to what one binding's round runs with,
	// on a host whose rounds bring their own candidates, registry and agents.
	// Nil means every binding runs with this runtime's own.
	ForRound func(rt Runtime, b store.Binding) Runtime

	// WithSettings narrows this runtime to one actor's settings of a chain, on a
	// host that runs other people's. Nil means the settings are this machine's
	// own.
	WithSettings func(rt Runtime, s remote.RoundSettings) (Runtime, error)

	// LimitSettings holds one actor's settings of a chain to what this host
	// allows now. Set where WithSettings is; nil changes nothing.
	LimitSettings func(rt Runtime, s remote.RoundSettings) remote.RoundSettings

	// RoundOutput is the output label an actor's agent has in the settings a
	// chain's round runs with; nil reads the config.
	RoundOutput func(actor, definition string) string

	// CannotRun says why this host cannot run a candidate at all; nil gates
	// nothing. ForRound sets it.
	CannotRun func(candidate.Candidate) string

	// NotesTravel is availability.Deps.NotesTravel. ForRound sets it.
	NotesTravel bool

	// LoginSent is availability.Deps.LoginSent. ForRound sets it.
	LoginSent func(candidate, login string) bool

	// RoundAgents plans how a launch runs the agents its round brought, and
	// with write puts their files in the round's own directory. Nil means the
	// definitions installed in the harness's home. ForRound sets it.
	RoundAgents func(b store.Binding, kind string, role harness.RoleSpec, write bool) (*harness.RoundAgents, error)

	// Usage reads what a round consumed from the harness's own record.
	// Nil means every round records Basis unknown, note "no reader".
	Usage usage.Reader

	// Prices is ~/.config/relevo/prices.json over the embedded default. The
	// zero value prices nothing, so every estimate is unknown.
	Prices usage.Prices

	// Fetcher reads the newest published release tag for the day-cached
	// staleness check. Nil means no check runs at all.
	Fetcher release.Fetcher

	Now       func() time.Time
	Remote    RemoteClient
	Transport remote.TreeTransport

	// NewID mints a consult id. Nil means a crypto/rand id.
	NewID func() string

	// StartedAt is when this daemon process started; zero means unknown
	// (CLI one-shots, tests), which disables the daemon-restart-relaunch
	// check: a builder can never be "lost to a daemon restart" if
	// the daemon does not know when it itself started.
	StartedAt time.Time

	// Watched is the daemon's in-memory record of the processes it has seen
	// alive. A nil *Watched has seen nothing, so CLI one-shots never report
	// a pid as seen.
	Watched *Watched

	// AuthGrace is the daemon's in-memory record of when each binding's server
	// first answered a transient auth error. A nil *AuthGrace never expires, so
	// CLI one-shots never halt on a transient 401.
	AuthGrace *AuthGrace

	// Roles checks whether a harness kind's shipped role files are present
	// on disk, so a candidate whose harness has none installed is gated
	// before it is picked. Nil means no check.
	Roles harness.RoleChecker

	// Scope is the template a served headless round's ProcSpec.Scope is
	// filled from; its Unit is always empty here, since startRound fills in
	// the per-round unit name. Nil means no scopes.
	Scope *spawn.ScopeSpec

	// HeldCPUs returns the cores held by live rounds other than the binding
	// named self, in every store that shares this host's pool. Nil
	// means the local census, which reads only the caller's tx.
	HeldCPUs func(tx *store.Tx, self string) ([]int, error)

	// CPUTopology answers the sibling groups and speeds the round CPU picker
	// spreads by. Nil reads the host's sysfs; tests pin it so the picked sets
	// never depend on the machine running them.
	CPUTopology func(pool []int) spawn.CPUTopology

	// Channels arbitrates a mastermind's mailbox between the daemon and a live
	// `relevo push` holder. Nil means no claims exist, so DeliverPending leaves
	// the entry pending for `relevo wait`.
	Channels delivery.ClaimStore

	// Waits is where `relevo wait` records that it is polling, so a status
	// read can tell a pull payload a live wait is about to collect from one
	// nobody is coming for. Nil means no registrations exist and every wait
	// reads as not live, which is the safe direction: a payload nobody is
	// waiting on still escalates.
	Waits delivery.WaitClaimStore

	// MasterMinds is the mastermind registry. bind, add and ask resolve their
	// mastermind through it, and the daemon back-fills a binding with no
	// MasterMindID set. Nil means no registry is configured and resolution then
	// fails with ErrNoMasterMind.
	MasterMinds mastermind.Registry

	// ProcStart reads a process's start time in Unix seconds, the pid-reuse
	// defence mastermind.Resolve's host step needs. Nil means the host step
	// cannot run, and resolution falls through to the session.
	ProcStart func(pid int) (int64, error)

	// MuseHost is the nearest ancestor of the caller's parent pid whose
	// command name is `muse`, the host a muse record resolves and heals
	// through. Nil falls back to the parent pid.
	MuseHost func(ppid int) (pid int, ok bool)

	// OpencodeSession finds an opencode session id for the working directory.
	// Nil when sqlite3 is not on PATH or not configured.
	OpencodeSession func(cwd string, now time.Time) (string, error)

	// OpencodeSessionDir returns the working directory opencode recorded for
	// one session, so a caller holding only the session id can resolve its
	// repository. Nil when sqlite3 is not on PATH or not configured.
	OpencodeSessionDir func(sessionID string) (string, error)

	// Deliverers routes a mastermind-bound payload to that mastermind kind's own
	// push path. A kind
	// with no entry, and a nil map, leave the entry pending for `relevo wait`.
	Deliverers map[string]delivery.MasterMindDeliverer

	// SessionReaper deletes harness sessions relevo abandoned, so a harness
	// that resumes its own sessions cannot restart a round relevo wrote off.
	// Nil means deletes are skipped and the abandoned entries stay on the
	// binding.
	SessionReaper SessionDeleter

	// CloseServedRound records an owned binding's closed round, through the
	// server package that owns the served close. Nil keeps the binding
	// unchanged.
	CloseServedRound func(ctx context.Context, rt Runtime, b store.Binding) store.Binding

	// KeepServed keeps the commits and the uncommitted work of an owned binding's last
	// round where they outlive its branch and its worktree. It runs before either goes,
	// and an error keeps both. Nil on a runtime that serves nobody.
	KeepServed func(ctx context.Context, rt Runtime, b store.Binding) error

	// FoldCheckCost folds a settled check's measurement into its round's cost
	// sample, raising the sample's burst to the max. Nil on runtimes without
	// a cost root, so the local daemon records nothing.
	FoldCheckCost func(b store.Binding, closedRound int, r *store.Rusage)

	// CostRoot is the serve root the cost history lives under; empty
	// disables recording.
	CostRoot string

	// RoundBurst answers the memory burst in bytes a binding's round may
	// reach, from that binding's cost history. Nil on local runtimes, and nil
	// means the round's scope carries no MemoryHigh. ok false, or a
	// non-positive burst, means the same: no MemoryHigh.
	RoundBurst func(b store.Binding) (burst int64, ok bool)

	// RoundCPUSize answers the CPU set size a binding's round should get
	// from its cost history. Nil on local runtimes, and nil or ok false
	// means the configured round_cpus.
	RoundCPUSize func(b store.Binding) (size int, ok bool)

	// RemoteSend ships rounds to a remote server through internal/uplink.
	// It has no nil guard: a send without the hook fails on the nil call
	// rather than silently skipping the server.
	RemoteSend RemoteSendDeps
}

// RoleRegistry returns the runtime's roles registry: the one loaded from
// roles.json when it was set, else the legacy derivation of Candidates and
// Policy, built on demand. It never returns nil.
func (rt Runtime) RoleRegistry() *roles.Registry {
	if rt.Registry != nil {
		return rt.Registry
	}
	return resolve.LegacyRegistry(rt.Candidates, rt.Policy)
}

// AvailabilityDeps builds internal/availability's Deps from rt. Now carries
// through nil-safe as time.Now, since a zero Runtime has no clock; the roles
// registry is passed as the lazy builder rt.RoleRegistry, so availability
// never builds it eagerly.
//
// A served runtime sets GatesLocal beside the server's Gates, and Gates then binds
// to their union (gateunion.go): one gate per subject, every write landing in the
// server's.
func AvailabilityDeps(rt Runtime) availability.Deps {
	now := rt.Now
	if now == nil {
		now = time.Now
	}
	gates := rt.Gates
	if gates != nil && rt.GatesLocal != nil {
		gates = gateUnion{GateStore: gates, host: rt.GatesLocal, now: now}
	}
	return availability.Deps{
		Store:        rt.Store,
		Candidates:   rt.Candidates,
		Accounts:     rt.Accounts,
		Gates:        gates,
		History:      historyDB(rt),
		Now:          now,
		Roles:        rt.Roles,
		RoleRegistry: rt.RoleRegistry,
		InFlight:     inFlightOf(rt),
		CannotRun:    rt.CannotRun,
		NotesTravel:  rt.NotesTravel,
		LoginSent:    rt.LoginSent,
	}
}

// historyDB is the handle the histories are reached through:
// History where a runtime sets one, else DB; a runtime that sets neither is
// a machine with no database and reads empty.
func historyDB(rt Runtime) *db.DB {
	if rt.History != nil {
		return rt.History
	}
	return rt.DB
}

// captureDeps builds internal/capture's Deps from rt. Git carries through
// nil-safe: a nil rt.Git converts to a nil capture.Git, since both are true
// nil interfaces at the assignment.
func captureDeps(rt Runtime) capture.Deps {
	return capture.Deps{Git: rt.Git, Store: rt.Store}
}

// consultDeps builds internal/consult's Deps from rt. Git carries through
// nil-safe (both are true nil interfaces at the assignment); Seen and
// LostToRestart close over the daemon's watch set, so a runtime with none reads
// as "never seen" exactly as lostToRestart's nil rule does.
func consultDeps(rt Runtime) consult.Deps {
	now := rt.Now
	if now == nil {
		now = time.Now
	}
	return consult.Deps{
		Store:  rt.Store,
		Runner: rt.Runner,
		Git:    rt.Git,
		Now:    now,
		NewID:  rt.NewID,
		Seen: func(pid int, startedAt int64) {
			rt.Watched.Mark(pid, startedAt)
		},
		LostToRestart: func(pid int, startedAt int64) bool {
			return lostToRestart(rt, pid, startedAt)
		},
		Scope: func(kind, owner, name string, round int, id string) *spawn.ScopeSpec {
			k := scopeKind(kind)
			return scopeFor(rt, store.Binding{}, k, scopeUnitNameFor(k, owner, name, round, id), "")
		},
		Usage: func(ctx context.Context, b store.Binding, c store.Consult, end time.Time) *usage.Usage {
			return recordUsage(ctx, rt, consultSource(rt, b, c, end))
		},
		Delivery: deliveryDeps(rt),
		ResolveReviewer: func() (candidate.Candidate, harness.RoleSpec, harness.Tier, error) {
			res, err := resolve.ResolveRole(rt.RoleRegistry(), rt.Candidates, availability.Gates(AvailabilityDeps(rt)), "", "reviewer")
			if err != nil {
				return candidate.Candidate{}, harness.RoleSpec{}, "", err
			}
			c := res.Candidate
			role, err := rt.RoleRegistry().Spec("reviewer", c.Harness)
			if err != nil {
				return candidate.Candidate{}, harness.RoleSpec{}, "", err
			}
			return c, role, verifyTier(rt, c), nil
		},
	}
}

// deliveryDeps builds internal/delivery's Deps from rt. The Channels interface
// carries through nil-safe: a nil rt.Channels stays a nil delivery.ClaimStore,
// since the assignment is between identical interface types.
func deliveryDeps(rt Runtime) delivery.Deps {
	return delivery.Deps{
		Store:       rt.Store,
		Now:         rt.Now,
		Channels:    rt.Channels,
		Deliverers:  rt.Deliverers,
		MasterMinds: rt.MasterMinds,
	}
}

// ErrRemoteUnavailable is returned when a remote operation is attempted without a configured remote client.
var ErrRemoteUnavailable = errors.New("no remote client configured; run relevo config server key and relevo config server add")

type RemoteClient interface {
	WhoAmI(ctx context.Context, server string) (remote.WhoAmI, error)
	CreateBinding(ctx context.Context, server string, req remote.CreateBindingRequest) (remote.BindingView, error)
	GetBinding(ctx context.Context, server, name string) (remote.BindingView, error)
	// StartRound's retryOnUnreachable is the caller's answer to whether the
	// server advertised remote.FeatureIdempotentSend: only a server that
	// dedupes a repeated send may be sent the same round twice.
	// force carries SendOptions.Force to the server's own seed-cap check, and
	// is gated on remote.FeatureForce before the call.
	// settings is an encoded remote.RoundSettings, gated on
	// remote.FeatureRoundSettings before the call.
	StartRound(ctx context.Context, server, name string, round int, plan, settings []byte, bundle io.Reader, tier, candidate string, force bool, tags []remote.TagRef, retryOnUnreachable bool, verify *bool) (remote.BindingView, error)
	RoundFile(ctx context.Context, server, name string, round int, kind string) (io.ReadCloser, error)
	RoundFileFrom(ctx context.Context, server, name string, round int, kind string, from int64) (io.ReadCloser, remote.FileRange, error)
	// RoundArtifacts and RoundArtifact read a closed reader round's artifacts;
	// a server that does not advertise remote.FeatureReaders answers 404.
	RoundArtifacts(ctx context.Context, server, name string, round int) (remote.ArtifactList, error)
	RoundArtifact(ctx context.Context, server, name string, round int, rel string) (io.ReadCloser, error)
	RoundBundle(ctx context.Context, server, name string, round int, since string) (io.ReadCloser, error)
	// Unconfirmed lists the closed rounds the server still waits for this client to
	// collect, the oldest first. RoundManifest names all of one, RoundContent reads one
	// of its files from an offset on, and ConfirmRound tells the server that all of it
	// is held. binding is the server's record id in these three, as it is in
	// RoundBundle for such a round.
	Unconfirmed(ctx context.Context, server string) ([]remote.UnconfirmedRound, error)
	RoundManifest(ctx context.Context, server, binding string, round int) (remote.Manifest, error)
	RoundContent(ctx context.Context, server, binding string, round int, hash string, from int64) (io.ReadCloser, error)
	ConfirmRound(ctx context.Context, server, binding string, round int, req remote.ConfirmRequest) error
	Unavailable(ctx context.Context, server, name, token, reason string, until time.Time) error
	Available(ctx context.Context, server, subject string) (remote.AvailableResponse, error)
	Done(ctx context.Context, server, name string) (remote.BindingView, error)
	Unbind(ctx context.Context, server, name string, force bool) (remote.UnbindResponse, error)
	Resume(ctx context.Context, server, name string) (remote.BindingView, error)
	Stop(ctx context.Context, server, name string) (remote.BindingView, error)
	// CreateChain's retry is safe only because the server dedupes an
	// identical create: a repeated request answers 200 with the chain's
	// current view rather than creating a second chain.
	CreateChain(ctx context.Context, server string, req remote.CreateChainRequest, bundle io.Reader) (remote.ChainView, error)
	GetChain(ctx context.Context, server, name string) (remote.ChainView, error)
	ChainStop(ctx context.Context, server, name string) (remote.ChainStopResponse, error)
	ChainResume(ctx context.Context, server, name string, req remote.ChainResumeRequest) (remote.ChainView, error)
	ChainDone(ctx context.Context, server, name string) (remote.ChainView, error)
	CreateCheck(ctx context.Context, server, name string, req remote.CreateCheckRequest) (remote.CheckView, error)
	GetCheck(ctx context.Context, server, name, id string) (remote.CheckView, error)
	SetGate(ctx context.Context, server, name string, req remote.SetGateRequest) error
}
