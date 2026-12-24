package relevo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
)

// loginEntry is one claude account of a machine's config.
type loginEntry struct{ name, pool, dir string }

// withLogins is rt after its accounts were replaced and the daemon read them.
func withLogins(t *testing.T, rt Runtime, logins ...loginEntry) Runtime {
	t.Helper()
	list := []map[string]any{}
	for _, l := range logins {
		list = append(list, map[string]any{"name": l.name, "harness": "claude", "groups": []string{l.pool}, "config_dir": l.dir})
	}
	body, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	putConfig(t, rt, config.Accounts, string(body))
	return reloadedConfig(t, rt)
}

// loginDirOf is the login a started process runs on, "" for the harness's
// default one.
func loginDirOf(spec spawn.ProcSpec) string {
	dir := ""
	for _, e := range spec.Env {
		if v, ok := strings.CutPrefix(e, "CLAUDE_CONFIG_DIR="); ok {
			dir = v
		}
	}
	return dir
}

func lastSpec(t *testing.T, rt Runtime) spawn.ProcSpec {
	t.Helper()
	specs := rt.Runner.(*fakeRunner).specs
	if len(specs) == 0 {
		t.Fatal("nothing was started")
	}
	return specs[len(specs)-1]
}

func logNotes(t *testing.T, rt Runtime, name string) string {
	t.Helper()
	var out []string
	for _, e := range chainLog(t, rt, name) {
		out = append(out, e.Note)
	}
	return strings.Join(out, "\n")
}

const workLoginGone = "the claude login work is no longer configured"

// A login that is removed in the middle of a chain takes its candidates with it:
// the rounds that follow go to the next of the chain's list, a member that
// already ran too, and never to the harness's default login.
func TestChainMovesOnFromACandidateWhoseLoginIsGone(t *testing.T) {
	t.Parallel()
	work, spare := loginEntry{"work", "test", t.TempDir()}, loginEntry{"spare", "other", t.TempDir()}
	rt := withLogins(t, chainConfigRuntime(t), work, spare)
	startedChain(t, rt, ChainOptions{})
	if got := loginDirOf(lastSpec(t, rt)); got != work.dir {
		t.Fatalf("builder started on %q, want the work login", got)
	}

	rt = withLogins(t, rt, spare)
	chainBuilderClose(t, rt, "shop", chainDoneBody())
	chainReaderClose(t, rt, "shop-rev", chainVerdictBody("changes"))
	chainReaderClose(t, rt, "shop-plan", chainPlanBody())
	if round := chainBinding(t, rt, "shop").Round; round != 2 {
		t.Fatalf("builder round = %d, want the correction's 2", round)
	}
	specs := rt.Runner.(*fakeRunner).specs
	if len(specs) != 4 {
		t.Fatalf("%d processes started, want 4", len(specs))
	}
	for i, spec := range specs[1:] {
		if got := loginDirOf(spec); got != spare.dir {
			t.Errorf("process %d runs on login %q, want spare's %q", i+1, got, spare.dir)
		}
	}
	for _, name := range []string{"shop", "shop-rev", "shop-plan"} {
		if b := chainBinding(t, rt, name); b.BuilderCandidate != "claude/other/m" || b.BuilderAccount != "spare" {
			t.Errorf("%s = %q on login %q, want claude/other/m on spare", name, b.BuilderCandidate, b.BuilderAccount)
		}
		if notes := logNotes(t, rt, name); !strings.Contains(notes, workLoginGone) {
			t.Errorf("%s log = %q, want why it moved on", name, notes)
		}
	}
}

// With nobody else to take the round, and for a candidate a person named, the
// chain stops with the reason, and a resume gives it what the machine has now.
func TestChainHaltsWhenAGoneLoginCannotBeReplaced(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		list string
		pins map[string]string
	}{
		"the only candidate": {list: `["claude/test/m"]`},
		"a named candidate":  {list: chainConfigList, pins: map[string]string{"reviewer": "claude/test/m"}},
	} {
		rt := chainConfigRuntime(t)
		putConfig(t, rt, config.Actors, chainConfigActors(tc.list))
		rt = withLogins(t, rt, loginEntry{"work", "test", t.TempDir()})
		startedChain(t, rt, ChainOptions{Candidates: tc.pins})

		rt = withLogins(t, rt)
		chainBuilderClose(t, rt, "shop", chainDoneBody())
		row := chainStoredRow(t, rt, "shop")
		if row.Status != string(chain.StatusHalted) || !strings.Contains(row.Reason, workLoginGone) {
			t.Errorf("%s: chain = %s (%s), want it halted with the login that is gone", name, row.Status, row.Reason)
		}
		if n := len(rt.Runner.(*fakeRunner).specs); n != 1 {
			t.Errorf("%s: %d processes started, want the builder's alone", name, n)
		}

		home := loginEntry{"home", "test", t.TempDir()}
		rt = withLogins(t, rt, home)
		resumeShop(t, rt, ResumeOptions{})
		if b := chainBinding(t, rt, "shop-rev"); b.BuilderCandidate != "claude/test/m" || loginDirOf(lastSpec(t, rt)) != home.dir {
			t.Errorf("%s: after the resume the reviewer is %q on %q, want claude/test/m on home", name, b.BuilderCandidate, loginDirOf(lastSpec(t, rt)))
		}
	}
}

// Another login the chain named for the pool takes over, and the record says so:
// a limit it hits is kept against the recorded one.
func TestChainRecordsTheLoginThatTookOver(t *testing.T) {
	t.Parallel()
	desk, home := loginEntry{"desk", "test", t.TempDir()}, loginEntry{"home", "test", t.TempDir()}
	rt := withLogins(t, chainConfigRuntime(t), desk, home)
	startedChain(t, rt, ChainOptions{})
	if got := chainBinding(t, rt, "shop-rev").BuilderAccount; got != "desk" {
		t.Fatalf("reviewer login = %q at the start, want desk", got)
	}

	rt = withLogins(t, rt, home)
	chainBuilderClose(t, rt, "shop", chainDoneBody())
	if b := chainBinding(t, rt, "shop-rev"); b.BuilderCandidate != "claude/test/m" || b.BuilderAccount != "home" || loginDirOf(lastSpec(t, rt)) != home.dir {
		t.Errorf("reviewer = %q recorded on %q, started on %q; want claude/test/m on home", b.BuilderCandidate, b.BuilderAccount, loginDirOf(lastSpec(t, rt)))
	}
}

// limitBuilder ends the process of the member name on a usage limit and lets the
// daemon act on it.
func limitBuilder(t *testing.T, rt Runtime, name string) store.Binding {
	t.Helper()
	b := chainBinding(t, rt, name)
	text := `{"type":"result","subtype":"success","is_error":true,"result":"You've hit your session limit · resets in 2h"}` + "\nrelevo-exit:1\n"
	// Every process of the round adds to one stream, and only what the last one
	// wrote is read.
	f, err := os.OpenFile(b.Builder.LogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	fr := rt.Runner.(*fakeRunner)
	fr.script(b.Builder.PID, false)
	fr.exit(b.Builder.PID, 1)
	return reconciled(t, rt, b)
}

// reconciled is b after one reconcile with its chain's settings, saved as the
// daemon saves it.
func reconciled(t *testing.T, rt Runtime, b store.Binding) store.Binding {
	t.Helper()
	next, err := reconcile(t, rt.forRound(b), b)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := rt.Store.Save(next); err != nil {
		t.Fatal(err)
	}
	return next
}

// A limit on one login of a pool moves the round to the next one, its process as
// well as its record, and the candidate is left only when every login is used up.
func TestALimitMovesTheProcessToTheNextLogin(t *testing.T) {
	t.Parallel()
	desk, home, spare := loginEntry{"desk", "test", t.TempDir()}, loginEntry{"home", "test", t.TempDir()}, loginEntry{"spare", "other", t.TempDir()}
	rt := withLogins(t, chainConfigRuntime(t), desk, home, spare)
	startedChain(t, rt, ChainOptions{})
	if got := loginDirOf(lastSpec(t, rt)); got != desk.dir {
		t.Fatalf("builder started on %q, want desk", got)
	}

	b := limitBuilder(t, rt, "shop")
	if b.BuilderCandidate != "claude/test/m" || b.BuilderAccount != "home" || loginDirOf(lastSpec(t, rt)) != home.dir {
		t.Fatalf("after desk's limit: %q recorded on %q, started on %q; want claude/test/m on home", b.BuilderCandidate, b.BuilderAccount, loginDirOf(lastSpec(t, rt)))
	}

	// The harness finds its session only under the login that wrote it.
	rt = loseProcess(rt, &b, true)
	b = reconciled(t, rt, b)
	if n := len(rt.Runner.(*fakeRunner).specs); n != 3 || b.BuilderAccount != "home" || loginDirOf(lastSpec(t, rt)) != home.dir {
		t.Fatalf("after a restart: start %d recorded on %q, on %q; want a third one on home", n, b.BuilderAccount, loginDirOf(lastSpec(t, rt)))
	}

	b = limitBuilder(t, rt, "shop")
	if b.BuilderCandidate != "claude/other/m" || b.BuilderAccount != "spare" || loginDirOf(lastSpec(t, rt)) != spare.dir {
		t.Errorf("after home's limit: %q recorded on %q, started on %q; want claude/other/m on spare", b.BuilderCandidate, b.BuilderAccount, loginDirOf(lastSpec(t, rt)))
	}
	var limited []string
	for _, e := range rateLimitedEntries(loadLedger(t, rt)) {
		limited = append(limited, e.Subject)
	}
	if want := []string{"test@desk", "test@home"}; !slices.Equal(limited, want) {
		t.Errorf("limited = %v, want %v", limited, want)
	}
}

// installAgent puts the chain's own agent into a login's home.
func installAgent(t *testing.T, l loginEntry, doc []byte) {
	t.Helper()
	rel, ok := harness.AccountDefinitionPath("claude", "mine")
	if !ok {
		t.Fatal("claude has no place for an agent")
	}
	path := filepath.Join(l.dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, doc, 0o644); err != nil {
		t.Fatal(err)
	}
}

// The agent is compared in the home the process runs in: one that is edited in the
// second login alone is brought with the round there.
func TestTheNextLoginRunsTheChainsAgent(t *testing.T) {
	t.Parallel()
	desk, home := loginEntry{"desk", "test", t.TempDir()}, loginEntry{"home", "test", t.TempDir()}
	rt := withLogins(t, chainConfigRuntime(t), desk, home)
	startedChain(t, rt, ChainOptions{})
	installAgent(t, desk, storedRounds(t, rt, "shop")["builder"].Agents["mine"].Files["claude"])
	installAgent(t, home, []byte("edited"))

	limitBuilder(t, rt, "shop")
	if spec := lastSpec(t, rt); loginDirOf(spec) != home.dir || !slices.Contains(spec.Argv, "--agents") {
		t.Errorf("started %v on %q, want the chain's agent brought to home", spec.Argv, loginDirOf(spec))
	}
}

// A login whose home has not the agent, which no round can carry, is passed over:
// the limit moves the round on in the list instead of halting it on that login.
func TestALimitPassesALoginThatCannotRunTheAgent(t *testing.T) {
	t.Parallel()
	desk, bare, spare := loginEntry{"desk", "test", t.TempDir()}, loginEntry{"bare", "test", t.TempDir()}, loginEntry{"spare", "other", t.TempDir()}
	doc := nativeAgentDoc
	installAgent(t, desk, []byte(doc))
	installAgent(t, spare, []byte(doc))
	rt := chainConfigRuntime(t)
	putConfig(t, rt, config.Agents, fmt.Sprintf(`{"mine":{"shape":"writer","native":{"claude":{"agent":"mine"}},"files":{"claude":%q}}}`,
		base64.StdEncoding.EncodeToString([]byte(doc))))
	rt = withLogins(t, rt, bare, desk, spare)
	startedChain(t, rt, ChainOptions{})
	if got := loginDirOf(lastSpec(t, rt)); got != desk.dir {
		t.Fatalf("builder started on %q, want desk, the login that has the agent", got)
	}
	b := limitBuilder(t, rt, "shop")
	if why := withLogins(t, rt, bare, spare).forRound(b).CannotRun(candidate.Candidate{Harness: "claude", Provider: "test", Model: "m"}); !strings.Contains(why, "its agent is not installed") {
		t.Errorf("without desk the candidate cannot run because %q, want the agent named", why)
	}
	if b.State != store.StateActive || b.BuilderCandidate != "claude/other/m" || loginDirOf(lastSpec(t, rt)) != spare.dir {
		t.Errorf("after the limit the builder is %s (%s) on %q, started on %q; want claude/other/m on spare", b.State, b.Halt, b.BuilderCandidate, loginDirOf(lastSpec(t, rt)))
	}
}

// A round whose process is gone is started again without a send. It obeys the same
// rule, after a daemon restart and after an exit without a report.
func TestRelaunchObeysAGoneLogin(t *testing.T) {
	t.Parallel()
	for name, restarted := range map[string]bool{"lost to a restart": true, "exited without a report": false} {
		for _, pinned := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, pinned %t", name, pinned), func(t *testing.T) {
				t.Parallel()
				spare := loginEntry{"spare", "other", t.TempDir()}
				rt := withLogins(t, chainConfigRuntime(t), loginEntry{"work", "test", t.TempDir()}, spare)
				opts := ChainOptions{}
				if pinned {
					opts.Candidates = map[string]string{"builder": "claude/test/m"}
				}
				startedChain(t, rt, opts)
				rt = withLogins(t, rt, spare)

				b := chainBinding(t, rt, "shop")
				fr := rt.Runner.(*fakeRunner)
				rt = loseProcess(rt, &b, restarted)
				next, err := reconcile(t, rt.forRound(b), b)
				if err != nil {
					t.Fatalf("Reconcile: %v", err)
				}
				if pinned {
					if next.State != store.StateNeedsYou || !strings.Contains(next.Halt, workLoginGone) || len(fr.specs) != 1 {
						t.Errorf("%s (%s) after %d starts, want it halted with the login that is gone", next.State, next.Halt, len(fr.specs))
					}
					return
				}
				if next.BuilderCandidate != "claude/other/m" || loginDirOf(lastSpec(t, rt)) != spare.dir || next.RoundSwitches != 0 {
					t.Errorf("went on with %q on %q after %d counted switches (%s), want claude/other/m on spare", next.BuilderCandidate, loginDirOf(lastSpec(t, rt)), next.RoundSwitches, next.Halt)
				}
				if notes := logNotes(t, rt, "shop"); !strings.Contains(notes, workLoginGone) {
					t.Errorf("log = %q, want why it moved on", notes)
				}
			})
		}
	}
}

// With nobody else to take it, the round that was running halts with the reason.
func TestRelaunchHaltsWhenAGoneLoginLeavesNobody(t *testing.T) {
	t.Parallel()
	for name, restarted := range map[string]bool{"lost to a restart": true, "exited without a report": false} {
		rt := chainConfigRuntime(t)
		putConfig(t, rt, config.Actors, chainConfigActors(`["claude/test/m"]`))
		rt = withLogins(t, rt, loginEntry{"work", "test", t.TempDir()})
		startedChain(t, rt, ChainOptions{})
		rt = withLogins(t, rt)
		b := chainBinding(t, rt, "shop")
		rt = loseProcess(rt, &b, restarted)
		next, err := reconcile(t, rt.forRound(b), b)
		if err != nil {
			t.Fatalf("%s: Reconcile: %v", name, err)
		}
		if n := len(rt.Runner.(*fakeRunner).specs); next.State != store.StateNeedsYou || !strings.Contains(next.Halt, workLoginGone) || n != 1 {
			t.Errorf("%s: %s (%s) after %d starts, want it halted with the login that is gone", name, next.State, next.Halt, n)
		}
	}
}

// loseProcess makes b's process one the daemon lost in a restart, or one that
// exited cleanly with a session, which is nudged on the same candidate.
func loseProcess(rt Runtime, b *store.Binding, restarted bool) Runtime {
	b.Builder.StreamSessionID = "sess-1"
	fr := rt.Runner.(*fakeRunner)
	fr.script(b.Builder.PID, false)
	if restarted {
		rt.StartedAt = time.Unix(b.Builder.StartedAt+60, 0)
		rt.Watched = NewWatched()
		return rt
	}
	rt.Watched.Mark(b.Builder.PID, b.Builder.StartedAt)
	fr.exit(b.Builder.PID, 0)
	return rt
}

// nativeAgentDoc is an agent no round can carry, so a login runs it only where it
// is installed as the chain has it.
const nativeAgentDoc = "---\nname: mine\ndescription: d\npermissionMode: plan\n---\nBuild it.\n"

// movedLoginChain is a chain whose builder runs on desk and has a session there,
// and then loses desk: another login of the pool is left, and, with edited, desk
// is still configured but cannot run the chain's agent any more.
func movedLoginChain(t *testing.T, list string, edited bool) (Runtime, loginEntry) {
	t.Helper()
	desk, home, spare := loginEntry{"desk", "test", t.TempDir()}, loginEntry{"home", "test", t.TempDir()}, loginEntry{"spare", "other", t.TempDir()}
	for _, l := range []loginEntry{desk, home, spare} {
		installAgent(t, l, []byte(nativeAgentDoc))
	}
	rt := chainConfigRuntime(t)
	putConfig(t, rt, config.Agents, fmt.Sprintf(`{"mine":{"shape":"writer","native":{"claude":{"agent":"mine"}},"files":{"claude":%q}}}`,
		base64.StdEncoding.EncodeToString([]byte(nativeAgentDoc))))
	putConfig(t, rt, config.Actors, chainConfigActors(list))
	rt = withLogins(t, rt, desk, home, spare)
	startedChain(t, rt, ChainOptions{})
	if got := loginDirOf(lastSpec(t, rt)); got != desk.dir {
		t.Fatalf("builder started on %q, want desk", got)
	}
	if edited {
		installAgent(t, desk, []byte("edited"))
		return rt, home
	}
	return withLogins(t, rt, home, spare), home
}

// A session is only under the login that wrote it, so a round that goes on under
// another login starts over there: no start is spent on a session that is not
// there, the candidate stays, and nothing is counted.
func TestARoundThatLeavesItsLoginStartsOver(t *testing.T) {
	t.Parallel()
	for name, restarted := range map[string]bool{"lost to a restart": true, "exited without a report": false} {
		for _, edited := range []bool{false, true} {
			for _, list := range []string{chainConfigList, `["claude/test/m"]`} {
				t.Run(fmt.Sprintf("%s, agent edited %t, list %s", name, edited, list), func(t *testing.T) {
					t.Parallel()
					rt, home := movedLoginChain(t, list, edited)
					b := chainBinding(t, rt, "shop")
					startedAt := b.RoundStartedAt
					rt = loseProcess(rt, &b, restarted)
					next := reconciled(t, rt, b)

					spec := lastSpec(t, rt)
					if n := len(rt.Runner.(*fakeRunner).specs); n != 2 || next.State != store.StateActive || next.BuilderCandidate != "claude/test/m" ||
						next.BuilderAccount != "home" || loginDirOf(spec) != home.dir {
						t.Fatalf("after %d starts: %s (%s) with %q recorded on %q, started on %q; want a second start of claude/test/m on home",
							n, next.State, next.Halt, next.BuilderCandidate, next.BuilderAccount, loginDirOf(spec))
					}
					argv := strings.Join(spec.Argv, " ")
					if strings.Contains(argv, "sess-1") || !strings.Contains(argv, rt.Store.PromptPath("shop", next.Round)) {
						t.Errorf("argv = %q, want the round's prompt and no session of desk", argv)
					}
					if next.RoundSwitches != 0 || len(next.RoundExcluded) != 0 || !next.RoundStartedAt.Equal(startedAt) {
						t.Errorf("switches %d, excluded %v, started at %s; want none, none and %s", next.RoundSwitches, next.RoundExcluded, next.RoundStartedAt, startedAt)
					}
					if notes := logNotes(t, rt, "shop"); !strings.Contains(notes, "relaunched builder (") || strings.Contains(notes, "resumed session") {
						t.Errorf("log = %q, want a relaunch and no resume", notes)
					}
				})
			}
		}
	}
}

// The login to record is the one the process gets, without naming one where none
// was recorded, and the old one stays on record while no login is left.
func TestStartLogin(t *testing.T) {
	t.Parallel()
	rt := withLogins(t, chainConfigRuntime(t), loginEntry{"home", "test", t.TempDir()}, loginEntry{"work", "test", t.TempDir()})
	c, err := rt.Candidates.Resolve("claude/test/m")
	if err != nil {
		t.Fatal(err)
	}
	none := rt
	none.Accounts = nil
	for name, tc := range map[string]struct {
		rt             Runtime
		recorded, want string
	}{
		"none recorded":          {rt, "", ""},
		"still there":            {rt, "work", "work"},
		"gone, another is there": {rt, "desk", "home"},
		"gone, and nothing is":   {none, "desk", "desk"},
	} {
		if got := startLogin(tc.rt, store.Binding{BuilderAccount: tc.recorded}, c); got != tc.want {
			t.Errorf("%s: login = %q, want %q", name, got, tc.want)
		}
	}
}

// A placed writer's login is its server's, so the one this machine lost says
// nothing about whether the next round can run.
func TestPlacedWriterOutlivesALoginGoneHere(t *testing.T) {
	t.Parallel()
	rt, _ := placedWriterRuntime(t, chainCheckFake())
	rt = withLogins(t, rt, loginEntry{"work", "test", t.TempDir()})
	startedChain(t, rt, ChainOptions{})
	rt = withLogins(t, rt)
	b := chainBinding(t, rt, "shop")
	next, res, _, err := repickForRound(rt.forRound(b), b, false, false)
	if err != nil || res != nil || next.BuilderCandidate != "claude/test/m" {
		t.Errorf("repick = %q, %v, %v; want claude/test/m kept", next.BuilderCandidate, res, err)
	}
}

// The line a person's send prints names the builder it left and why.
func TestRepickLineSaysTheBuilderCannotRun(t *testing.T) {
	t.Parallel()
	rt := withLogins(t, chainConfigRuntime(t), loginEntry{"work", "test", t.TempDir()})
	startedChain(t, rt, ChainOptions{})
	rt = withLogins(t, rt)
	b := chainBinding(t, rt, "shop")
	own := rt.forRound(b)
	next, res, why, err := repickForRound(own, b, false, false)
	if err != nil || res == nil || next.BuilderCandidate != "claude/other/m" {
		t.Fatalf("repick = %q, %v, %v", next.BuilderCandidate, res, err)
	}
	if line := repickLine(own, b.BuilderCandidate, why, *res); !strings.Contains(line, "cannot run; ") || !strings.Contains(line, workLoginGone) {
		t.Errorf("line = %q, want the reason", line)
	}
	if _, _, _, err := repickForRound(own, b, true, false); err == nil || !strings.Contains(err.Error(), workLoginGone) {
		t.Errorf("a named candidate: err = %v, want it refused with the reason", err)
	}
}

// agentGone says the config's agent is no longer in the harness's home.
type agentGone struct{ name string }

func (g agentGone) Missing(_ string, definitions []string) []string {
	for _, d := range definitions {
		if d == g.name {
			return []string{d}
		}
	}
	return nil
}

// An agent that was deleted after the start is brought with the round, so its
// absence from the harness's home does not stop the chain.
func TestRunningChainOutlivesAnAgentDeletedFromTheHarness(t *testing.T) {
	t.Parallel()
	rt := chainConfigRuntime(t)
	startedChain(t, rt, ChainOptions{})
	rt.Roles = agentGone{"mine"}
	b := chainBinding(t, rt, "shop")
	if got := rt.forRound(b).Roles.Missing("claude", []string{"mine"}); len(got) != 0 {
		t.Errorf("missing for the chain's builder = %v, want none: the round brings it", got)
	}
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		own := rt.forRound(b)
		next, err := switchBuilder(context.Background(), own, tx, b, "test", true, false)
		if err != nil {
			return err
		}
		if next.State != store.StateActive || next.Builder.PID == 0 {
			t.Errorf("after a switch the builder is %s (%s), want it running", next.State, next.Halt)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
