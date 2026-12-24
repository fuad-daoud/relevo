package remote

import (
	"encoding/json"
	"time"

	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/usage"
)

// FeatureChain is the WhoAmI.Features token a server advertises when it
// accepts POST /v1/chains and drives the chain on its own daemon, serving
// GET /v1/chains/{name} and the stop, resume and done routes on it.
const FeatureChain = "chain"

// FeatureWorkflow is the WhoAmI.Features token a server advertises when it
// takes the workflow definition on chain create.
const FeatureWorkflow = "workflow"

// CodeChainRunning is a 409: the chain is already running, so a request that
// wanted it otherwise cannot proceed.
const CodeChainRunning Code = "chain_running"

// CodeChainHalted is a 409: a stop found the chain halted with no open member
// round, so the answer is the one that names `relevo done`.
const CodeChainHalted Code = "chain_halted"

// CodeChainStillHalted is a 409: a resume found the chain still halted, so the
// answer is the halt's own reason, not an internal failure. It is the wire
// twin of relevo.ErrChainStillHalted, which the client re-types as a refusal.
const CodeChainStillHalted Code = "chain_still_halted"

// ChainSettings is the configuration a chain view shows: the settings its
// workflow's params hold. It mirrors chain.Settings; internal/remote does not
// import internal/chain, so the two are converted at the edges.
type ChainSettings struct {
	MaxCorrections int    `json:"max_corrections,omitempty"`
	ReviewerActor  string `json:"reviewer_actor,omitempty"`
	PlannerActor   string `json:"planner_actor,omitempty"`
	SecurityActor  string `json:"security_actor,omitempty"`
	Security       bool   `json:"security,omitempty"`
	Gate           string `json:"gate,omitempty"`
	Regate         int    `json:"regate,omitempty"`
}

// CreateChainRequest is the multipart create of POST /v1/chains: the "chain"
// field carries this JSON, and, when the client has one, a "bundle" file part
// carries the base bundle.
type CreateChainRequest struct {
	Name       string   `json:"name"`
	RepoID     string   `json:"repo_id"`
	BaseCommit string   `json:"base_commit"`
	Plans      []string `json:"plans,omitempty"`
	// Settings is what every actor Workflow can reach runs with until the chain
	// ends or is resumed, whatever the server's own config says. A client older
	// than the field sends none and is refused.
	Settings ChainRoundSettings `json:"round_settings,omitempty"`
	// Named are the actors of Settings whose first candidate a person named for
	// this chain. It runs although a gate covers it, and is never swapped at a
	// window edge.
	Named              []string          `json:"named,omitempty"`
	Feature            string            `json:"feature,omitempty"`
	Ticket             string            `json:"ticket,omitempty"`
	Subdir             string            `json:"subdir,omitempty"`
	Trimpath           string            `json:"trimpath,omitempty"`
	Author             *GitIdentity      `json:"author,omitempty"`
	ClientInstallation string            `json:"client_installation,omitempty"`
	Workflow           json.RawMessage   `json:"workflow,omitempty"`
	ClientActorIDs     map[string]string `json:"client_actor_ids,omitempty"`
}

// ClosedRoundView is one closed member round's facts: the facts BindingView
// carries for ClosedRound, but for any round.
type ClosedRoundView struct {
	Round         int      `json:"round"`
	ReportOutcome string   `json:"report_outcome,omitempty"`
	GateResult    string   `json:"gate_result,omitempty"`
	Stopped       string   `json:"stopped,omitempty"`
	ReportNote    string   `json:"report_note,omitempty"`
	Switches      []string `json:"switches,omitempty"`
	DiffNote      string   `json:"diff_note,omitempty"`
	DiffCommits   int      `json:"diff_commits,omitempty"`
	DiffTree      string   `json:"diff_tree,omitempty"`
	// DirtyCommit is the round's uncommitted work at
	// refs/relevo/<name>/round-<Round>, "" when the round closed clean. The
	// server retains it for the round it last closed only, so an older
	// round ships "" rather than another round's commit.
	DirtyCommit string        `json:"dirty_commit,omitempty"`
	Usage       *usage.Usage  `json:"usage,omitempty"`
	Rusage      *store.Rusage `json:"rusage,omitempty"`
	// PriorTokens is the tokens the server's earlier builders in this round
	// used. Nil when zero, and nil from a server older than the field.
	PriorTokens *usage.Tokens `json:"prior_tokens,omitempty"`
	// RoundStartedAt is when the round's builder actually began on the server:
	// the admit that spawned it, or the prompt handoff for a round that was
	// never queued. The binding-level RoundStartedAt answers only for the
	// binding's current round, so a per-round stamp is the only way a client
	// learns when an older round of this member began. Zero from a server
	// older than the field, and zero for a round the server never recorded a
	// start for.
	RoundStartedAt time.Time `json:"round_started_at,omitempty"`
	// QueuedAt is when the server accepted this round into its builder queue,
	// zero for a round that was handed straight to a builder. Paired with
	// RoundStartedAt it is the round's queue wait; zero from a server older
	// than the field.
	QueuedAt time.Time `json:"queued_at,omitempty"`
}

// Rounds holds the closed rounds the client has not confirmed, ascending.
type ChainMemberView struct {
	Part  string      `json:"part"`
	Name  string      `json:"name"`
	Actor string      `json:"actor,omitempty"`
	View  BindingView `json:"view"`
	// ClientBindingID is the id the member's rounds are kept for: the one the sender's own
	// member has, or gets when it makes one after a resume added it.
	ClientBindingID string `json:"client_binding_id,omitempty"`
	// Pinned says a person named View.Candidate. The chain's machine keeps it
	// first in what a resume sends, also when its actor has it switched off.
	Pinned bool              `json:"pinned,omitempty"`
	Rounds []ClosedRoundView `json:"rounds,omitempty"`
}

type ChainEventView struct {
	Seq    int       `json:"seq"`
	TS     time.Time `json:"ts"`
	Phase  string    `json:"phase,omitempty"`
	Step   string    `json:"step,omitempty"`
	Member string    `json:"member,omitempty"`
	Round  int       `json:"round,omitempty"`
	Plan   int       `json:"plan,omitempty"`
	Event  string    `json:"event,omitempty"`
	Action string    `json:"action,omitempty"`
	Reason string    `json:"reason,omitempty"`
}

type ChainView struct {
	Name            string            `json:"name"`
	Status          string            `json:"status,omitempty"`
	Reason          string            `json:"reason,omitempty"`
	Phase           string            `json:"phase,omitempty"`
	Step            string            `json:"step,omitempty"`
	Plan            int               `json:"plan,omitempty"`
	Plans           int               `json:"plans,omitempty"`
	Corrections     int               `json:"corrections,omitempty"`
	AwaitingMember  string            `json:"awaiting_member,omitempty"`
	AwaitingRound   int               `json:"awaiting_round,omitempty"`
	Base            string            `json:"base,omitempty"`
	Branch          string            `json:"branch,omitempty"`
	Feature         string            `json:"feature,omitempty"`
	Ticket          string            `json:"ticket,omitempty"`
	PlanStartCommit string            `json:"plan_start_commit,omitempty"`
	Settings        ChainSettings     `json:"settings,omitempty"`
	Findings        int               `json:"findings,omitempty"`
	Members         []ChainMemberView `json:"members,omitempty"`
	Trace           []ChainEventView  `json:"trace,omitempty"`
	Workflow        json.RawMessage   `json:"workflow,omitempty"`
	State           json.RawMessage   `json:"state,omitempty"`
	// Notice says what the server changed about the settings a create or a resume
	// sent, "" when nothing.
	Notice       string `json:"notice,omitempty"`
	WorktreeKept string `json:"worktree_kept,omitempty"`
	KeptReason   string `json:"kept_reason,omitempty"`
}

// ChainResumeRequest is the body of POST /v1/chains/{name}/resume.
type ChainResumeRequest struct {
	// Settings replace what the chain's rounds ran with, whole: the sender's
	// machine as it is now, for every actor the resumed workflow can reach. A
	// client older than the field sends none and is refused.
	Settings ChainRoundSettings `json:"round_settings,omitempty"`
	// Named are the actors of Settings whose first candidate a person named in
	// this resume. An actor without one keeps the candidate its member has while
	// Settings still list it.
	Named []string `json:"named,omitempty"`
	// From re-enters the chain at this step instead of the one it halted on.
	From string `json:"from,omitempty"`
	// Params overrides the workflow's params, keyed by param name: the check, the
	// budgets and the actors of the steps are among them.
	Params map[string]string `json:"params,omitempty"`
	// ClientInstallation and ClientActorIDs link the members this resume adds to the
	// sender's own, as in a create. A member the chain has keeps the link it has.
	ClientInstallation string            `json:"client_installation,omitempty"`
	ClientActorIDs     map[string]string `json:"client_actor_ids,omitempty"`
}

type ChainStopResponse struct {
	Round  int       `json:"round"`
	Action string    `json:"action"`
	Chain  ChainView `json:"chain"`
}
