package store

import (
	"encoding/json"
	"fmt"
)

// A binding is stored as two JSON documents. One is what any machine may read of
// it, and the other is what only means something on the machine that wrote it: its
// directories, its processes, the sessions it talks to. The live fields are in
// neither, see liveOverlay, and nor are the closed and the confirmed round of a served
// binding, which the rows of served_round tell.
//
// Each half is the Binding itself with the fields of the other shadowed: an outer
// field hides an embedded one of the same key, and a nil omitted is not written. So
// a field added to Binding is in the shared half until it is named here, and
// TestEveryBindingFieldIsOnOneSide fails until someone has decided.

// omitted stands where a key must not be written.
type omitted *struct{}

// sharedBinding is the half any machine may read.
type sharedBinding struct {
	*bindingAlias

	CWD                    omitted `json:"cwd,omitempty"`
	MasterMind             omitted `json:"planner,omitempty"`
	GateRun                omitted `json:"gate_run,omitempty"`
	CheckRun               omitted `json:"check_run,omitempty"`
	AbandonedSessions      omitted `json:"abandoned_sessions,omitempty"`
	Worktree               omitted `json:"worktree,omitempty"`
	Repo                   omitted `json:"repo,omitempty"`
	RemoteUnreachableSince omitted `json:"remote_unreachable_since,omitempty"`
	RemoteFileFailures     omitted `json:"remote_file_failures,omitempty"`
	OwedChain              omitted `json:"owed_chain,omitempty"`
	OwedRepair             omitted `json:"owed_repair,omitempty"`
	OwedVerify             omitted `json:"owed_verify,omitempty"`

	Builder     sharedRunner    `json:"runner"`
	RepoRef     *sharedRepoRef  `json:"repo_ref,omitempty"`
	LastVerdict *sharedVerdict  `json:"last_verdict,omitempty"`
	Serve       *sharedServe    `json:"serve,omitempty"`
	Progress    *sharedProgress `json:"progress,omitempty"`
	Consults    []sharedConsult `json:"consults,omitempty"`
}

type sharedRunner struct {
	Kind   string `json:"kind"`
	Mode   Mode   `json:"mode,omitempty"`
	Server string `json:"server,omitempty"`
}

type sharedRepoRef struct {
	OriginURL string `json:"origin_url,omitempty"`
}

type sharedVerdict struct {
	*Verdict
	Findings omitted `json:"findings,omitempty"`
}

type sharedServe struct {
	*ServeFacts
	BareRepo    omitted `json:"bare_repo,omitempty"`
	LastSeen    omitted `json:"last_seen,omitempty"`
	ClosedRound omitted `json:"closed_round,omitempty"`
	Confirmed   omitted `json:"acked_round,omitempty"`
}

type sharedProgress struct {
	*Progress
	SampledAt  omitted `json:"sampled_at,omitempty"`
	OutputAt   omitted `json:"output_at,omitempty"`
	CPUTicks   omitted `json:"cpu_ticks,omitempty"`
	CPUTicksAt omitted `json:"cpu_ticks_at,omitempty"`
}

type sharedConsult struct {
	*consultAlias
	Endpoint     omitted `json:"endpoint,omitempty"`
	AskPath      omitted `json:"ask_path,omitempty"`
	FindingsPath omitted `json:"findings_path,omitempty"`
}

// localBinding is the half that stays on the machine that wrote it.
type localBinding struct {
	CWD               string             `json:"cwd"`
	MasterMind        Endpoint           `json:"planner"`
	Builder           localRunner        `json:"runner"`
	GateRun           *GateRun           `json:"gate_run,omitempty"`
	CheckRun          *CheckRun          `json:"check_run,omitempty"`
	AbandonedSessions []AbandonedSession `json:"abandoned_sessions,omitempty"`
	Worktree          string             `json:"worktree,omitempty"`
	Repo              string             `json:"repo,omitempty"`
	RepoRef           *localRepoRef      `json:"repo_ref,omitempty"`
	LastVerdict       *localVerdict      `json:"last_verdict,omitempty"`
	Serve             *localServe        `json:"serve,omitempty"`
	Consults          []localConsult     `json:"consults,omitempty"`
	OwedChain         *OwedChainClose    `json:"owed_chain,omitempty"`
	OwedRepair        int                `json:"owed_repair,omitempty"`
	OwedVerify        string             `json:"owed_verify,omitempty"`

	// Live is the version of the live document that goes with this one.
	Live uint64 `json:"live,omitempty"`
}

// localRunner is the runner's endpoint without the fields of the shared half and
// without the live ones.
type localRunner struct {
	*Endpoint
	Kind         omitted `json:"kind,omitempty"`
	Mode         omitted `json:"mode,omitempty"`
	Server       omitted `json:"server,omitempty"`
	StreamOffset omitted `json:"stream_offset,omitempty"`
	RemoteStatus omitted `json:"remote_status,omitempty"`
	RemoteLive   omitted `json:"remote_live,omitempty"`
}

type localRepoRef struct {
	CommonDir string `json:"common_dir,omitempty"`
}

type localVerdict struct {
	Findings string `json:"findings,omitempty"`
}

type localServe struct {
	BareRepo string `json:"bare_repo,omitempty"`
}

// localConsult belongs to the consult at the same index of the shared half. The two
// are only ever written together.
type localConsult struct {
	Endpoint     Endpoint `json:"endpoint"`
	AskPath      string   `json:"ask_path,omitempty"`
	FindingsPath string   `json:"findings_path,omitempty"`
}

// splitBinding returns the two documents of b. Equal bindings give equal bytes, which
// is how a save that changes nothing is recognised.
func splitBinding(b Binding) (doc, local []byte, err error) { return splitWith(b, 0) }

// splitWith is splitBinding for a binding whose live document has that version.
func splitWith(b Binding, live uint64) (doc, local []byte, err error) {
	if doc, err = json.Marshal(sharedOf(&b)); err != nil {
		return nil, nil, fmt.Errorf("marshal binding %q: %w", b.Name, err)
	}
	half := localOf(&b)
	half.Live = live
	if local, err = json.Marshal(half); err != nil {
		return nil, nil, fmt.Errorf("marshal binding %q: %w", b.Name, err)
	}
	return doc, local, nil
}

func sharedOf(b *Binding) sharedBinding {
	out := sharedBinding{
		bindingAlias: (*bindingAlias)(b),
		Builder:      sharedRunner{Kind: b.Builder.Kind, Mode: b.Builder.Mode, Server: b.Builder.Server},
	}
	if b.RepoRef != nil {
		out.RepoRef = &sharedRepoRef{OriginURL: b.RepoRef.OriginURL}
	}
	if b.LastVerdict != nil {
		out.LastVerdict = &sharedVerdict{Verdict: b.LastVerdict}
	}
	if b.Serve != nil {
		out.Serve = &sharedServe{ServeFacts: b.Serve}
	}
	if b.Progress != nil {
		out.Progress = &sharedProgress{Progress: b.Progress}
	}
	for i := range b.Consults {
		out.Consults = append(out.Consults, sharedConsult{consultAlias: (*consultAlias)(&b.Consults[i])})
	}
	return out
}

func localOf(b *Binding) localBinding {
	out := localBinding{
		CWD:               b.CWD,
		MasterMind:        b.MasterMind,
		Builder:           localRunner{Endpoint: &b.Builder},
		GateRun:           b.GateRun,
		CheckRun:          b.CheckRun,
		AbandonedSessions: b.AbandonedSessions,
		Worktree:          b.Worktree,
		Repo:              b.Repo,
		OwedChain:         b.OwedChain,
		OwedRepair:        b.OwedRepair,
		OwedVerify:        b.OwedVerify,
	}
	if b.RepoRef != nil {
		out.RepoRef = &localRepoRef{CommonDir: b.RepoRef.CommonDir}
	}
	if b.LastVerdict != nil {
		out.LastVerdict = &localVerdict{Findings: b.LastVerdict.Findings}
	}
	if b.Serve != nil {
		out.Serve = &localServe{BareRepo: b.Serve.BareRepo}
	}
	for _, c := range b.Consults {
		out.Consults = append(out.Consults, localConsult{Endpoint: c.Endpoint, AskPath: c.AskPath, FindingsPath: c.FindingsPath})
	}
	return out
}

// joinBinding puts the two documents together again. An empty local half is another
// machine's binding: its directories and processes read as none.
func joinBinding(doc, local []byte) (Binding, error) {
	b, _, err := joinWith(doc, local)
	return b, err
}

// joinWith is joinBinding that also returns the version of the live document.
func joinWith(doc, local []byte) (b Binding, live uint64, err error) {
	if err := json.Unmarshal(doc, &b); err != nil {
		return Binding{}, 0, err
	}
	if len(local) == 0 {
		return b, 0, nil
	}
	half := localBinding{Builder: localRunner{Endpoint: &Endpoint{}}}
	if err := json.Unmarshal(local, &half); err != nil {
		return Binding{}, 0, err
	}
	half.applyTo(&b)
	return b, half.Live, nil
}

func (l localBinding) applyTo(b *Binding) {
	b.CWD, b.MasterMind = l.CWD, l.MasterMind
	b.GateRun, b.CheckRun, b.AbandonedSessions = l.GateRun, l.CheckRun, l.AbandonedSessions
	b.Worktree, b.Repo = l.Worktree, l.Repo
	b.OwedChain, b.OwedRepair, b.OwedVerify = l.OwedChain, l.OwedRepair, l.OwedVerify

	runner := *l.Builder.Endpoint
	runner.Kind, runner.Mode, runner.Server = b.Builder.Kind, b.Builder.Mode, b.Builder.Server
	b.Builder = runner

	if l.RepoRef != nil && b.RepoRef != nil {
		b.RepoRef.CommonDir = l.RepoRef.CommonDir
	}
	if l.LastVerdict != nil && b.LastVerdict != nil {
		b.LastVerdict.Findings = l.LastVerdict.Findings
	}
	if l.Serve != nil && b.Serve != nil {
		b.Serve.BareRepo = l.Serve.BareRepo
	}
	for i, c := range l.Consults {
		if i < len(b.Consults) {
			b.Consults[i].Endpoint, b.Consults[i].AskPath, b.Consults[i].FindingsPath = c.Endpoint, c.AskPath, c.FindingsPath
		}
	}
}
