package relevo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/launch"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// killServed is the actor of a reviewer's round that ran on a server and is collected here.
const killServed = "served reviewer"

// killChain is a builder whose two rounds a chain sends, and killRegate a builder whose
// failing check buys it a repair round, and killVerify one whose round a reviewer is to
// check: their close owes what follows it.
const (
	killChain  = "chain builder"
	killRegate = "builder with a repair"
	killVerify = "builder with a verify"
)

// The state folder a re-executed test binary works on, the step it dies at, 0 for one that
// only counts them, and the actor whose round it is.
const (
	killDirEnv   = "RELEVO_KILL_CHILD_DIR"
	killStepEnv  = "RELEVO_KILL_CHILD_STEP"
	killActorEnv = "RELEVO_KILL_CHILD_ACTOR"
)

// TestKillAtEveryStepOfSavingARound kills a process at each step that the database and the
// files folder take while a round is started, closed and saved late. What is left must be
// whole, and the next process must get the round to the same end. A reader's round is
// another case, because its close changes the working copy of its output after it is saved,
// and so is a round of a server, because its close holds all that the server tells of it.
// So are a chain's round, a round whose check fails and one that a reviewer is to check:
// their close is saved before the chain moves on, the repair round starts or the reviewer
// does, and the next process must do that once.
func TestKillAtEveryStepOfSavingARound(t *testing.T) {
	if dir := os.Getenv(killDirEnv); dir != "" {
		workUntilKilled(t, dir, os.Getenv(killActorEnv))
		return
	}
	t.Parallel()
	for _, actor := range []string{"builder", "reviewer", killServed, killChain, killRegate, killVerify} {
		t.Run(actor, func(t *testing.T) {
			t.Parallel()
			killAtEveryStep(t, actor)
		})
	}
}

func killAtEveryStep(t *testing.T, actor string) {
	names, done := killChild(t, t.TempDir(), actor, 0)
	if !done {
		t.Fatalf("a child that is not killed did not get to the end: %v", names)
	}
	phases := []string{"start", "close", "late"}
	if actor != "builder" && actor != killVerify {
		phases = phases[:2] // its round closes when nothing can come late
	}
	for _, phase := range phases {
		for _, step := range []string{"begun", "write", "commit", "committed"} {
			if !slices.Contains(names, phase+" "+step) {
				t.Errorf("no step %q while the round is at %q: %v", step, phase, names)
			}
		}
		if phase != "start" && !slices.Contains(names, phase+" rename") {
			t.Errorf("no file is saved while the round is at %q: %v", phase, names)
		}
	}
	for n := range len(names) {
		t.Run(strconv.Itoa(n+1)+" "+names[n], func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if at, done := killChild(t, dir, actor, n+1); done {
				t.Fatalf("the child was not killed: %v", at)
			}
			w := settling(reopenedWorld(t, killRuntime(t, dir, actor)))
			// A process of the killed one is not this one's, which would otherwise make one
			// with the same pid and take it for that.
			w.fr.nextPID += 1000
			w.requireWhole(t)
			w.workThrough(t, dir, actor, func(string) {})
			w.requireWhole(t)
			switch actor {
			case killServed:
				w.requireCollected(t)
			case killChain:
				w.requireChainDone(t)
			case killRegate:
				w.requireRepaired(t)
			case killVerify:
				w.requireVerified(t)
			default:
				w.requireFinished(t, actor)
			}
		})
	}
}

// killRuntime is the runtime of every process that works on dir.
func killRuntime(t *testing.T, dir, actor string) Runtime {
	t.Helper()
	// Without newTestRuntime's own databases, which each of the many steps would make in vain:
	// reopenedWorld takes dir's for all that is saved.
	rt := Runtime{
		Store:      storetest.At(t, filepath.Join(dir, "state")),
		Candidates: candidateSet(t, testCandidatesJSON),
		Runner:     newFakeRunner(),
		ProcStart:  func(int) (int64, error) { return 0, errors.New("no proc start in tests") },
		DiskFree:   plentyDisk,
		Git:        &fakeGit{headCommitID: "head1"},
	}
	switch actor {
	case killServed:
		mb := 1
		rt.Policy.ArtifactMaxMB, rt.Remote = &mb, stoppedOverTheCap()
	case killChain:
		rt.Registry = rolesFileRegistry(t, rt.Candidates, rt.Policy, chainRows())
	case killVerify:
		rt.Git = verifyTrees{&fakeGit{headCommitID: "head1"}}
		rt.Candidates = candidateSet(t, testTwoReviewerJSON)
		rt.Policy.Order = map[string][]string{"reviewer": {testClaudeRef}}
	}
	return rt
}

// settling makes every lock of w's store settle first what a killed process left, as
// each relevo that opens the stores does.
func settling(w *toldWorld) *toldWorld {
	launch.SettleWith(w.rt.Store, w.rt.Runner, w.rt.Now)
	return w
}

// stoppedOverTheCap is a server with a round of which there is everything to tell that a
// close can bring: a diff, two switches, a stop, and files over the limit. The nudge that
// the view names among the switches is not one, so the log here must not hold it.
func stoppedOverTheCap() *fakeRemote {
	fr := readerClosedRemote()
	fr.getBindingResp.Switches = []string{"switched builder (a)", nudgeNote, "switched builder (b)"}
	fr.getBindingResp.DiffNote = "3 files"
	fr.getBindingResp.Stopped = "killed"
	fr.roundArtifactsResp.Files = []remote.ArtifactFile{{Rel: "findings.md", Size: 13}, {Rel: "big.bin", Size: 3 << 20}}
	return fr
}

// killChild runs the work in another process on dir until it dies at a step. It returns the
// steps that process took and whether it got to the end.
func killChild(t *testing.T, dir, actor string, at int) (steps []string, done bool) {
	t.Helper()
	tmp := filepath.Join(dir, "tmp")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestKillAtEveryStepOfSavingARound$", "-test.v")
	cmd.Env = append(os.Environ(), killDirEnv+"="+dir, killActorEnv+"="+actor, killStepEnv+"="+strconv.Itoa(at), "TMPDIR="+tmp, "GOTMPDIR="+tmp, "TMP="+tmp)
	out, err := cmd.CombinedOutput()
	for line := range strings.Lines(string(out)) {
		if name, ok := strings.CutPrefix(strings.TrimSpace(line), "step: "); ok {
			steps = append(steps, name)
		}
	}
	if err != nil && (at == 0 || len(steps) != at) {
		t.Fatalf("the child: %v\n%s", err, out)
	}
	return steps, err == nil
}

func workUntilKilled(t *testing.T, dir, actor string) {
	last, err := strconv.Atoi(os.Getenv(killStepEnv))
	if err != nil {
		t.Fatal(err)
	}
	w := settling(toldWorldOf(t, killRuntime(t, dir, actor)))

	var mu sync.Mutex
	phase, taken := "", 0
	step := func(name string) {
		// Never unlocked by the last one, so no other goroutine gets any further.
		mu.Lock()
		if phase == "" {
			mu.Unlock()
			return
		}
		fmt.Printf("\nstep: %s %s\n", phase, name)
		if taken++; taken != last {
			mu.Unlock()
			return
		}
		me, err := os.FindProcess(os.Getpid())
		if err == nil {
			err = me.Kill()
		}
		if err != nil {
			panic(err)
		}
		select {}
	}
	db.Step, filestore.Step = step, step
	w.workThrough(t, dir, actor, func(next string) {
		mu.Lock()
		defer mu.Unlock()
		phase = next
	})
}

// workThrough gets webshop's first round from wherever it is to its end: it is started, its
// runner reports and lives on, the daemon closes it, and what the runner writes after that
// is saved late. A reader ends with its report, as its round does not close before.
func (w *toldWorld) workThrough(t *testing.T, dir, actor string, phase func(string)) {
	t.Helper()
	switch actor {
	case killServed:
		w.collectThrough(t, phase)
		return
	case killChain:
		w.chainThrough(t, phase)
		return
	case killRegate:
		w.repairThrough(t, dir, phase)
		return
	}
	ctx := context.Background()
	plan := filepath.Join(dir, "plan.md")
	if err := os.WriteFile(plan, []byte("do it"), 0o644); err != nil {
		t.Fatal(err)
	}
	role, opts := actor, SendOptions{}
	if actor == killVerify {
		role, opts.Verify = "builder", ptr(true)
		w.survivors(t)
	}

	phase("start")
	_, err := w.rt.Store.Load("webshop")
	if errors.Is(err, store.ErrNotFound) {
		_, err = Bind(ctx, w.rt, BindOptions{Name: "webshop", Role: role, Candidate: testClaudeRef, MasterMindID: testMasterMindName, CWD: "/repo", NoGate: true})
	}
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	b := w.webshop(t)
	first := b
	first.Round = 1
	report := reportPathFor(w.rt, first)
	// Only a runner writes a report, so one that is there says the round was started.
	if _, err := os.Stat(report); err != nil && b.Round == 1 && b.Builder.PID == 0 {
		if _, err := Send(ctx, w.rt, "webshop", plan, opts); err != nil {
			t.Fatalf("Send: %v", err)
		}
		b = w.webshop(t)
	}

	phase("close")
	stream := w.rt.Store.StreamPath("webshop", 1)
	if b.Round == 1 {
		if err := os.WriteFile(stream, []byte("{\"type\":\"system\"}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		w.fr.script(b.Builder.PID, true)
		w.closeRound(t, "webshop", "it is done")
		if actor == "reviewer" {
			if err := os.Remove(w.rt.Store.ReportPath("webshop", 1)); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(report), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(report, []byte(readerCloseFinal), 0o644); err != nil {
				t.Fatal(err)
			}
			w.exit(t, b.Builder.PID, stream)
		}
		w.now = w.now.Add(markerRusageGrace)
		w.ticks(t, 2)
	}

	phase("late")
	if b = w.webshop(t); b.Round != 2 {
		t.Fatalf("the round did not close: round %d is %s", b.Round, b.State)
	}
	if said, err := os.ReadFile(stream); err != nil || !strings.Contains(string(said), "relevo-exit") {
		w.exit(t, 1, stream)
	}
	w.ticks(t, 3)
	phase("")
}

// collectThrough is workThrough for a round that is on a server and is closed there.
func (w *toldWorld) collectThrough(t *testing.T, phase func(string)) {
	t.Helper()
	phase("start")
	if _, err := w.rt.Store.Load("webshop"); errors.Is(err, store.ErrNotFound) {
		b := readerRemoteBinding("zen")
		b.Name, b.CWD, b.Repo = "webshop", "/repo", "/repo"
		err = w.rt.Store.WithLock(func(tx *store.Tx) error {
			return tx.SaveWithLog(b, store.LogEntry{
				TS: w.now, Round: 1, Direction: store.DirToBuilder, Kind: store.KindPrompt, Payload: "do it", Confirmed: true,
			})
		})
		if err != nil {
			t.Fatalf("SaveWithLog: %v", err)
		}
	} else if err != nil {
		t.Fatalf("Load: %v", err)
	}
	phase("close")
	w.ticks(t, 3)
	phase("")
}

func (w *toldWorld) webshop(t *testing.T) store.Binding {
	t.Helper()
	b, err := w.rt.Store.Load("webshop")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return b
}

// requireWhole checks what must hold at any moment: the list has no gap and says what the
// rows say, and each file that a row or an entry names is there.
func (w *toldWorld) requireWhole(t *testing.T) {
	t.Helper()
	missing, err := dbtest.Untold(w.db)
	if err != nil || len(missing) > 0 {
		t.Errorf("the list does not tell of %v, %v", missing, err)
	}
	files, err := filestore.Open(db.FilesDir(w.db.Dir()))
	if err != nil {
		t.Fatal(err)
	}
	named := map[string]string{}
	bindings, err := w.db.Bindings()
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bindings {
		rows, err := w.db.RoundFileList(b.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range rows {
			named[f.Hash] = f.Name
		}
	}
	for _, e := range dbtest.Entries(t, w.db) {
		for _, hash := range e.Files {
			named[hash] = fmt.Sprintf("entry %d", e.Number)
		}
	}
	for hash, by := range named {
		r, err := files.Open(hash)
		if err == nil {
			_, err = io.Copy(io.Discard, r)
			_ = r.Close()
		}
		if err != nil {
			t.Errorf("the file of %s: %v", by, err)
		}
	}
}

// requireFinished checks the end that every way through the round has.
func (w *toldWorld) requireFinished(t *testing.T, actor string) {
	t.Helper()
	b, ok, err := w.db.LiveBinding("", "webshop")
	if err != nil || !ok {
		t.Fatalf("LiveBinding: %v, %v", ok, err)
	}
	owing, err := w.db.RoundsOwing(b.ID)
	if err != nil || len(owing) > 0 {
		t.Errorf("news of the rounds %v is still owed, %v", owing, err)
	}
	rows, err := w.db.RoundFileList(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range rows {
		names = append(names, f.Name)
	}
	report := "001-report.md"
	if actor == "reviewer" {
		report = "001-reviewer/findings.md"
		w.requireStripped(t, b.ID, report)
	}
	for _, want := range []string{"001-prompt.md", report, "001-runner.jsonl"} {
		if !slices.Contains(names, want) {
			t.Errorf("the files of the round are %v, without %s", names, want)
		}
	}
}

// requireStripped checks that the reader's output has no block, where it is saved and where
// its runner left it, and that nothing came after the end of the round.
func (w *toldWorld) requireStripped(t *testing.T, id, name string) {
	t.Helper()
	saved, _, err := w.rt.Store.ArchivedFile(id, name)
	if err != nil || string(saved) != readerCloseSummary {
		t.Errorf("the output is saved as %q, %v, want %q", saved, err, readerCloseSummary)
	}
	path := w.rt.Store.OutputPath("webshop", 1, "reviewer", "findings")
	left, err := os.ReadFile(path)
	if err != nil || string(left) != readerCloseSummary {
		t.Errorf("the working copy of the output is %q, %v, want %q", left, err, readerCloseSummary)
	}
	// Another time would make the copy one that was just written again.
	rows, err := w.rt.Store.SavedFiles(id)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(rows, func(f db.RoundFile) bool { return f.Name == name && f.MTime.Equal(info.ModTime()) }) {
		t.Errorf("the working copy is of %v, and no row of %s says that", info.ModTime(), name)
	}
	told := w.toldOf(t)
	if want := []string{"round webshop 1 started", "round webshop 1 finished"}; !slices.Equal(told, want) {
		t.Errorf("the list tells %q of the round, want %q", told, want)
	}
}

// requireCollected checks that all that the server told of the round is here: it is in the
// log of that round, the halt asks its owner, and the others are told of it.
func (w *toldWorld) requireCollected(t *testing.T) {
	t.Helper()
	b := w.webshop(t)
	if b.Round != 2 || b.State != store.StateNeedsYou || !strings.Contains(b.Halt, "artifacts over the cap") || b.OwedHalt != nil {
		t.Errorf("round %d is %s, halted for %q and owes %+v, want round 2 halted for the files and nothing owed", b.Round, b.State, b.Halt, b.OwedHalt)
	}
	log, err := w.rt.Store.ReadLog("webshop")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range log {
		if e.Round == 1 {
			got = append(got, string(e.Kind)+" "+strings.SplitN(e.Note, ":", 2)[0])
		}
	}
	want := []string{"prompt ", "diff 3 files", "report stopped", "switch switched builder (a)", "switch switched builder (b)", "stop stopped/killed", "halt artifacts over the cap"}
	if !slices.Equal(got, want) {
		t.Errorf("the log of the round is %q, want %q", got, want)
	}
	// The halt is the notice of a close that was saved before it, here as after a local round.
	if got, want := w.toldOf(t), []string{"round webshop 1 started", "round webshop 1 finished", "round webshop 1 later"}; !slices.Equal(got, want) {
		t.Errorf("the list tells %q of the round, want %q", got, want)
	}
}

// toldOf is what the list tells of the rounds of webshop.
func (w *toldWorld) toldOf(t *testing.T) []string {
	t.Helper()
	var told []string
	for _, e := range dbtest.Entries(t, w.db) {
		if e.Kind != entry.KindRound {
			continue
		}
		if line := toldLine(t, w.db, e); strings.HasPrefix(line, "round webshop ") {
			told = append(told, line)
		}
	}
	return told
}
