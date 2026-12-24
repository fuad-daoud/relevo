package relevo

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/launch"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

var errRelevoDied = errors.New("the relevo died here")

// survive runs act as a relevo that may die in it. A daemon's tick contains the death
// itself, as the lock is let go either way.
func survive(act func()) {
	defer func() {
		if r := recover(); r != nil && r != any(errRelevoDied) {
			panic(r)
		}
	}()
	act()
}

// A startKind brings a fresh runtime to the moment before its last start. act makes
// that start through the code production uses.
type startKind struct {
	name  string
	setup func(*testing.T) (Runtime, func(*testing.T, Runtime))
}

func tickOnce(t *testing.T, rt Runtime) {
	t.Helper()
	_ = NewDaemon(rt, time.Second).Tick(context.Background())
}

// locked calls fn under the state lock with the binding, as a verb does.
func locked(t *testing.T, rt Runtime, name string, fn func(*store.Tx, store.Binding) error) {
	t.Helper()
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		b, err := tx.Load(name)
		if err != nil {
			return err
		}
		return fn(tx, b)
	}); err != nil {
		t.Errorf("the start failed: %v", err)
	}
}

// exited makes the builder one that is gone, with a code or without a trailer.
func exited(fr *fakeRunner, b store.Binding, code ...int) {
	fr.script(b.Builder.PID, false)
	if len(code) > 0 {
		fr.exit(b.Builder.PID, code[0])
	}
}

func startKinds() []startKind {
	return []startKind{
		{"send", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			rt, _ := seedHeadless(t, newFakeRunner())
			plan := writePlan(t, "do it")
			return rt, func(t *testing.T, rt Runtime) {
				if _, err := Send(context.Background(), rt, "webshop", plan, SendOptions{}); err != nil {
					t.Errorf("Send: %v", err)
				}
			}
		}},
		{"a queued round", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			rt, _ := seedHeadless(t, newFakeRunner())
			if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "do it"), SendOptions{Defer: true}); err != nil {
				t.Fatal(err)
			}
			return at(rt, time.Minute), func(t *testing.T, rt Runtime) {
				if err := Admit(context.Background(), rt, "webshop"); err != nil {
					t.Errorf("Admit: %v", err)
				}
			}
		}},
		{"a switch", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			fr := newFakeRunner()
			rt, b := gateOnLimitSetup(t, fr)
			exited(fr, b, 1)
			return at(rt, time.Minute), tickOnce
		}},
		{"a relaunch after a daemon restart", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			fr := newFakeRunner()
			rt, b := sentHeadless(t, fr)
			exited(fr, b)
			rt.StartedAt, rt.Watched = time.Unix(b.Builder.StartedAt+60, 0), NewWatched()
			return at(rt, time.Minute), tickOnce
		}},
		{"a resumed session after a daemon restart", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			fr := newFakeRunner()
			rt, b := opencodeSent(t, fr)
			exited(fr, b)
			rt.StartedAt, rt.Watched = time.Unix(b.Builder.StartedAt+60, 0), NewWatched()
			return at(rt, time.Minute), tickOnce
		}},
		{"a round that starts over on another login", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			rt, b := cutOffOnAGoneLogin(t, newFakeRunner())
			if err := rt.Store.Save(b); err != nil {
				t.Fatal(err)
			}
			return rt, tickOnce
		}},
		{"a lost round whose login is gone", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			rt, b := cutOffOnAGoneLogin(t, newFakeRunner())
			rt = loseProcess(rt, &b, true)
			if err := rt.Store.Save(b); err != nil {
				t.Fatal(err)
			}
			return rt, tickOnce
		}},
		{"a nudge", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			fr := newFakeRunner()
			rt, b := seedClaudeHeadless(t, fr)
			b.Builder.StreamSessionID = "S1"
			if err := rt.Store.Save(b); err != nil {
				t.Fatal(err)
			}
			exited(fr, b, 0)
			return at(rt, time.Minute), tickOnce
		}},
		{"a frozen slice", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			rt, b := gateOnLimitSetup(t, newFakeRunner())
			b = freezeExit(t, rt, b, freezeFixtureLine+"\n")
			if err := rt.Store.Save(b); err != nil {
				t.Fatal(err)
			}
			return at(rt, time.Minute), tickOnce
		}},
		{"a repair round", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			rt, _ := sentHeadless(t, newFakeRunner())
			return rt, func(t *testing.T, rt Runtime) {
				locked(t, rt, "webshop", func(tx *store.Tx, b store.Binding) error {
					b.Round, b.Regate = 2, 1
					b.Builder = b.Builder.WithoutProcess()
					if err := tx.Save(b); err != nil {
						return err
					}
					next, err := startRepairRound(context.Background(), rt, tx, b, store.GateRecord{Result: "fail"}, 1)
					if err != nil {
						return err
					}
					return tx.Save(next)
				})
			}
		}},
		{"a gate", gateStart(0)},
		{"a gate lost to a daemon restart", gateStart(9001)},
		{"a served check", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			rt, _, _ := servedCheckEnv(t)
			return rt, func(t *testing.T, rt Runtime) {
				startCheck(t, rt, remote.CreateCheckRequest{ID: "c1", Command: "make check"})
			}
		}},
		{"a chain's check", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			rt, _, c := chainCheckFixture(t)
			return rt, func(t *testing.T, rt Runtime) { chainStartCheckForTest(t, rt, c, "check", "make check") }
		}},
		{"a chain's cleanup", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			rt, _, c := chainCheckFixture(t)
			return rt, func(t *testing.T, rt Runtime) {
				locked(t, rt, "shop", func(tx *store.Tx, _ store.Binding) error {
					_, err := chainStartCleanup(context.Background(), rt, tx, c, "clean", "make clean")
					return err
				})
			}
		}},
		{"a chain's round", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			rt, _ := chainRuntime(t)
			startedChain(t, rt, ChainOptions{})
			return rt, func(t *testing.T, rt Runtime) {
				locked(t, rt, "shop-rev", func(tx *store.Tx, b store.Binding) error {
					_, err := sendChainRound(context.Background(), rt, tx, b, "review the round")
					return err
				})
			}
		}},
		{"a chain's next round", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			rt, _ := chainRuntime(t)
			startFlowChain(t, rt, sameMemberFlow)
			return rt, func(t *testing.T, rt Runtime) {
				chainBuilderClose(t, rt, "shop", chainDoneBody())
			}
		}},
		{"a verify consult", func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
			fr := newFakeRunner()
			rt, b := sentHeadless(t, fr)
			rt.Git = &fakeGit{headCommitID: "head1"}
			rt.Candidates = candidateSet(t, testTwoReviewerJSON)
			rt.Policy.Order = map[string][]string{"reviewer": {testClaudeRef}}
			rt.NewID = func() string { return verifyConsultID }
			b.RoundVerify = true
			if err := rt.Store.Save(b); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(rt.Store.ReportPath("webshop", 1), []byte("done"), 0o644); err != nil {
				t.Fatal(err)
			}
			touch(t, rt.Store.DonePath("webshop", 1))
			exited(fr, b, 0)
			return rt, tickOnce
		}},
	}
}

// gateStart has a round wait for its gate: the first run, or one again because the
// process lost has gone with the last daemon.
func gateStart(lost int) func(*testing.T) (Runtime, func(*testing.T, Runtime)) {
	return func(t *testing.T) (Runtime, func(*testing.T, Runtime)) {
		fr := newFakeRunner()
		rt, b := sentBinding(t)
		rt.Runner, rt.StartedAt, rt.Watched = fr, baseTime, NewWatched()
		b.Gate = "make check"
		if lost != 0 {
			b.GateRun = &store.GateRun{
				PID: lost, StartedAt: baseTime.Add(-time.Minute).Unix(), Round: b.Round, Command: "make check",
			}
			fr.script(lost, false)
		}
		if err := rt.Store.Save(b); err != nil {
			t.Fatal(err)
		}
		return rt, func(t *testing.T, rt Runtime) {
			locked(t, rt, "webshop", func(tx *store.Tx, b store.Binding) error {
				next, _, _, err := gateStep(context.Background(), rt, tx, b)
				if err != nil {
					return err
				}
				return tx.Save(next)
			})
		}
	}
}

// What differs between two runs: the directories of the test, and the times the store
// itself takes from the clock of the machine.
var (
	testDir   = regexp.MustCompile(`/[^"]*/TestADeath[^"]*`)
	wallClock = regexp.MustCompile(`"(created|updated)_at": "[^"]*"`)
)

// recorded is everything the store says about the bindings, their logs, the chains and
// their checks, in a form two runs of the same steps agree on.
func recorded(t *testing.T, rt Runtime) string {
	t.Helper()
	bindings, err := rt.Store.List()
	if err != nil {
		t.Fatal(err)
	}
	var out []any
	for _, b := range bindings {
		log, err := rt.Store.ReadLog(b.Name)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b, log)
	}
	chains, err := rt.Store.Chains()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range chains {
		state, plans := string(c.StateJSON), string(c.PlanPathsJSON)
		c.ID, c.Machine, c.StateJSON, c.PlanPathsJSON = "", "", nil, nil
		out = append(out, c, state, plans)
		if err := rt.Store.WithLock(func(tx *store.Tx) error {
			for run := 1; ; run++ {
				row, err := tx.ChainCheck(c.Name, run)
				if errors.Is(err, store.ErrNotFound) {
					return nil
				}
				if err != nil {
					return err
				}
				row.ChainID = ""
				out = append(out, row)
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	body, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(body), rt.Store.Root(), "<root>")
	return wallClock.ReplaceAllString(testDir.ReplaceAllString(text, "<dir>"), "")
}

func openRunners(t *testing.T, rt Runtime) []db.Runner {
	t.Helper()
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	var out []db.Runner
	for _, owner := range []string{"", "tenant-a"} {
		rows, err := d.RunnersOpen(owner)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, rows...)
	}
	return out
}

// TestADeathInAnyStartLosesNothing has the relevo die between the process and its save,
// for every kind of start. The next one has to leave the store as the dead one would
// have, entries of the log included, and to start nothing more.
func TestADeathInAnyStartLosesNothing(t *testing.T) {
	t.Parallel()
	for _, kind := range startKinds() {
		t.Run(kind.name, func(t *testing.T) {
			t.Parallel()
			run := func(dies bool) (string, *fakeRunner) {
				rt, act := kind.setup(t)
				fr := runnerOf(t, rt)
				launch.SettleWith(rt.Store, fr, rt.Now)
				before := fr.started
				if dies {
					fr.diesAt = before + 1
				}
				survive(func() { act(t, rt) })
				if fr.started != before+1 {
					t.Fatalf("processes started = %d, want one", fr.started-before)
				}
				if fr.specs[len(fr.specs)-1].Token == "" {
					t.Error("the process has no token: its start was not recorded")
				}
				if err := rt.Store.SettleRunners(); err != nil {
					t.Fatal(err)
				}
				tickChains(context.Background(), rt)
				if open := openRunners(t, rt); len(open) != 0 {
					t.Errorf("%d starts are not settled", len(open))
				}
				return recorded(t, rt), fr
			}
			want, _ := run(false)
			got, fr := run(true)
			if got != want {
				t.Errorf("after the death:\n%s", firstDifference(want, got))
			}
			if len(fr.kills) != 0 {
				t.Errorf("killed %v, want the process to go on", fr.kills)
			}
		})
	}
}

func firstDifference(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	var out []string
	for i := 0; i < max(len(w), len(g)) && len(out) < 12; i++ {
		var a, b string
		if i < len(w) {
			a = w[i]
		}
		if i < len(g) {
			b = g[i]
		}
		if a != b {
			out = append(out, "want "+a, "got  "+b)
		}
	}
	return strings.Join(out, "\n")
}

// TestASwitchGivesTheReplacementAFullBudget: the round's clock starts again with the
// builder that replaces a failed one.
func TestASwitchGivesTheReplacementAFullBudget(t *testing.T) {
	t.Parallel()
	fr := newFakeRunner()
	rt, b := gateOnLimitSetup(t, fr)
	exited(fr, b, 1)
	rt = at(rt, time.Minute)
	tickOnce(t, rt)
	if got := loadWebshop(t, rt); fr.started != 2 || !got.RoundStartedAt.Equal(rt.Now()) {
		t.Errorf("%d starts, round started at %s, want the switch's %s", fr.started, got.RoundStartedAt, rt.Now())
	}
}
