package relevo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// damagedCopy is what a server answers for a saved file it cannot read back.
func damagedCopy() error {
	return &client.HTTPError{Status: 500, Body: remote.ErrorBody{Message: "the saved copy is damaged"}}
}

// tickToBudget ticks until one failure short of the budget, checks that nobody was asked
// for anything yet, and ticks once more.
func tickToBudget(t *testing.T, rt Runtime) store.Binding {
	t.Helper()
	d := NewDaemon(rt, time.Second)
	for n := 1; n <= catchUpFailureBudget; n++ {
		if err := d.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		b, err := rt.Store.Load("api")
		if err != nil {
			t.Fatal(err)
		}
		if b.RemoteFileFailures != n || b.Round != 1 || (b.State == store.StateNeedsYou) != (n == catchUpFailureBudget) {
			t.Fatalf("after %d failures: %d counted, %s at round %d", n, b.RemoteFileFailures, b.State, b.Round)
		}
	}
	b, err := rt.Store.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestAFileThatNeverComesNeedsItsOwner lets each file that a report waits for fail until
// the budget is used up: the binding then names the file, the round and the server, once.
// When the file comes after all, the round closes as if nothing had been.
func TestAFileThatNeverComesNeedsItsOwner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, file string
		reader     bool
		spoil      func(fr *fakeRemote)
	}{
		{"report", "001-report.md", false, nil},
		{"diff", "001-diff.patch", false, nil},
		{"log", "001-builder.log", false, nil},
		{"gate", "001-gate.log", false, nil},
		{"log", "001-builder.log", true, nil},
		{"artifact", "001-reviewer/" + oddRel, true, func(fr *fakeRemote) {
			whole := fr.roundArtifactFunc
			fr.roundArtifactFunc = func(ctx context.Context, server, name string, round int, rel string) (io.ReadCloser, error) {
				if rel == oddRel {
					return nil, damagedCopy()
				}
				return whole(ctx, server, name, round, rel)
			}
		}},
		{"list", "the list of files", true, func(fr *fakeRemote) { fr.roundArtifactsErr = damagedCopy() }},
	} {
		t.Run(fmt.Sprintf("%s reader=%v", tc.name, tc.reader), func(t *testing.T) {
			t.Parallel()
			st := storetest.New(t)
			b, remoteOf := remoteBinding("zen"), roundClosedRemote
			if tc.reader {
				b, remoteOf = readerRemoteBinding("zen"), readerClosedRemote
			}
			if err := st.Save(b); err != nil {
				t.Fatal(err)
			}
			fr, healthy := remoteOf(), remoteOf()
			if tc.spoil != nil {
				tc.spoil(fr)
			} else {
				fr.roundFileFunc = func(ctx context.Context, server, name string, round int, kind string) (io.ReadCloser, error) {
					if kind == tc.name {
						return nil, damagedCopy()
					}
					return healthy.roundFileFunc(ctx, server, name, round, kind)
				}
			}
			rt := Runtime{Store: st, Remote: fr, Transport: &fakeTransport{}, Now: func() time.Time { return baseTime }}

			got := tickToBudget(t, rt)
			if want := "cannot bring home " + tc.file + " of round 1 from zen: the saved copy is damaged"; got.Halt != want {
				t.Errorf("halt = %q, want %q", got.Halt, want)
			}
			if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			if told := haltEntries(t, rt, "api"); len(told) != 1 || told[0].Note != got.Halt {
				t.Errorf("halt entries = %+v, want the sentence once", told)
			}
			assertNoFetchTemps(t, st, "api", 1)

			rt.Remote = healthy
			if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			got, err := st.Load("api")
			if err != nil || got.State != store.StateActive || got.Halt != "" || got.Round != 2 || got.RemoteFileFailures != 0 {
				t.Errorf("after the file came: %s %q at round %d with %d failures, %v", got.State, got.Halt, got.Round, got.RemoteFileFailures, err)
			}
		})
	}
}

// TestAFileThatCannotBeWrittenHereNeedsItsOwner fails on this machine's side, in the
// fetch and in the install, and once while the binding still shows an earlier halt of the
// round.
func TestAFileThatCannotBeWrittenHereNeedsItsOwner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kind string
		reader     bool
		block      func(t *testing.T, st *store.Store)
		file       string
	}{
		{"the folder is a link", "report", false, func(t *testing.T, st *store.Store) {
			if err := os.MkdirAll(filepath.Dir(st.OutDir("api")), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), st.OutDir("api")); err != nil {
				t.Fatal(err)
			}
		}, "001-report.md"},
		{"a folder has the report's name", "report", false, func(t *testing.T, st *store.Store) {
			occupy(t, st.ReportPath("api", 1))
		}, "001-report.md"},
		{"a folder has the gate log's name", "gate", false, func(t *testing.T, st *store.Store) {
			occupy(t, st.GateLogPath("api", 1))
			// With one there too, the first is not moved out of the way.
			occupy(t, filepath.Join(st.OutDir("api"), "001-gate.log"))
		}, "001-gate.log"},
		{"a folder has an artifact's name", "", true, func(t *testing.T, st *store.Store) {
			occupy(t, filepath.Join(st.ArtifactDir("api", 1, "reviewer"), "site", "index.html"))
		}, "001-reviewer/site/index.html"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.New(t)
			b, fr := remoteBinding("zen"), roundClosedRemote()
			if tc.reader {
				b, fr = readerRemoteBinding("zen"), readerClosedRemote()
			} else {
				fr.roundFileFunc = func(_ context.Context, _, _ string, _ int, kind string) (io.ReadCloser, error) {
					if kind != "report" && kind != tc.kind {
						return nil, notFound(kind)
					}
					return io.NopCloser(strings.NewReader(kind + "\n")), nil
				}
			}
			b.State, b.Halt, b.HaltNotifiedRound = store.StateActive, "an earlier reason", 1
			if err := st.Save(b); err != nil {
				t.Fatal(err)
			}
			tc.block(t, st)
			// A bundle is read once, and each tick fetches it again.
			fr.roundBundleFunc = func(context.Context, string, string, int, string) (io.ReadCloser, error) {
				return io.NopCloser(strings.NewReader("bundle")), nil
			}
			got := tickToBudget(t, Runtime{Store: st, Remote: fr, Transport: &fakeTransport{}, Now: func() time.Time { return baseTime }})
			if want := "cannot bring home " + tc.file + " of round 1 from zen: "; !strings.HasPrefix(got.Halt, want) {
				t.Errorf("halt = %q, want it to begin with %q", got.Halt, want)
			}
		})
	}
}

func occupy(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(path, "taken"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestAFileHaltEndsWithTheFilesAndNotWithTheRound brings every file of a round that had
// used up its budget, while its bundle fails, or learns that there is no report: the
// sentence about the file is gone.
func TestAFileHaltEndsWithTheFilesAndNotWithTheRound(t *testing.T) {
	t.Parallel()
	const noReport = "zen closed round 1 without a report file"
	for name, spoil := range map[string]func(fr *fakeRemote, tr *fakeTransport){
		noReport: func(fr *fakeRemote, _ *fakeTransport) {
			fr.roundFileFunc = func(_ context.Context, _, _ string, _ int, kind string) (io.ReadCloser, error) {
				return nil, notFound(kind)
			}
		},
		"no bundle":           func(fr *fakeRemote, _ *fakeTransport) { fr.roundBundleErr = errors.New("no bundle") },
		"a bundle that fails": func(_ *fakeRemote, tr *fakeTransport) { tr.absorbErr = errors.New("bad object") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st := storetest.New(t)
			b := remoteBinding("zen")
			b.State, b.Halt, b.HaltNotifiedRound, b.RemoteFileFailures = store.StateNeedsYou, "cannot bring home", 1, catchUpFailureBudget
			if err := st.Save(b); err != nil {
				t.Fatal(err)
			}
			fr, tr := roundClosedRemote(), &fakeTransport{}
			spoil(fr, tr)
			rt := Runtime{Store: st, Remote: fr, Transport: tr, Now: func() time.Time { return baseTime }}
			if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			state, halt := store.StateActive, ""
			if name == noReport {
				state, halt = store.StateNeedsYou, noReport
			}
			got, err := st.Load("api")
			if err != nil || got.State != state || got.Halt != halt || got.RemoteFileFailures != 0 || got.Round != 1 {
				t.Errorf("binding = %s %q at round %d with %d failures, %v", got.State, got.Halt, got.Round, got.RemoteFileFailures, err)
			}
		})
	}
}

// TestAChainMembersFileThatNeverComesNeedsItsOwner pins the same for a chain that runs on
// a server, whose rounds the chain's pull brings home, prompts included.
func TestAChainMembersFileThatNeverComesNeedsItsOwner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, want string
		answer     func(kind string) error
		occupy     bool
	}{
		{"a damaged diff", "002-diff.patch of round 2 from zen: the saved copy is damaged", func(kind string) error {
			if kind == "diff" {
				return damagedCopy()
			}
			return nil
		}, false},
		{"a damaged prompt", "002-prompt.md of round 2 from zen: the saved copy is damaged", func(kind string) error {
			if kind == "plan" {
				return damagedCopy()
			}
			return nil
		}, false},
		{"a prompt over the limit", "002-prompt.md of round 2 from zen: it is larger than 1048576 bytes", nil, false},
		{"no report", "the report of round 2 from zen: the server has none", func(kind string) error {
			if kind == "report" {
				return notFound(kind)
			}
			return nil
		}, false},
		{"a report that cannot be put in its place", "002-report.md of round 2 from zen: ", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			whole := chainPullFiles()
			fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 2, 0, 0))
			rt := chainPullRuntime(t, fr)
			seedServerChain(t, rt, "shop")
			if tc.occupy {
				occupy(t, rt.Store.ReportPath("shop", 2))
			} else {
				fr.roundFileFunc = func(ctx context.Context, server, name string, round int, kind string) (io.ReadCloser, error) {
					if tc.answer == nil && kind == "plan" && round == 2 {
						return io.NopCloser(strings.NewReader(strings.Repeat("x", chainPullMaxPlanBytes+1))), nil
					}
					if tc.answer != nil && tc.answer(kind) != nil && round == 2 {
						return nil, tc.answer(kind)
					}
					return whole(ctx, server, name, round, kind)
				}
			}
			for n := 1; n <= catchUpFailureBudget+1; n++ {
				pullRounds(t, rt, "shop")
				b := chainBinding(t, rt, "shop")
				if b.RemoteFileFailures != min(n, catchUpFailureBudget) || b.Round != 2 || (b.State == store.StateNeedsYou) != (n >= catchUpFailureBudget) {
					t.Fatalf("after %d failures: %d counted, %s at round %d", n, b.RemoteFileFailures, b.State, b.Round)
				}
			}
			b := chainBinding(t, rt, "shop")
			if !strings.HasPrefix(b.Halt, "cannot bring home "+tc.want) {
				t.Errorf("halt = %q, want it to name %q", b.Halt, tc.want)
			}
			if told := haltEntries(t, rt, "shop"); len(told) != 1 {
				t.Errorf("halt entries = %+v, want one", told)
			}
			if tc.occupy {
				if err := os.RemoveAll(rt.Store.ReportPath("shop", 2)); err != nil {
					t.Fatal(err)
				}
			}
			fr.roundFileFunc = whole
			pullRounds(t, rt, "shop")
			if b := chainBinding(t, rt, "shop"); b.State != store.StateActive || b.Halt != "" || b.Round != 3 || b.RemoteFileFailures != 0 {
				t.Errorf("after the file came: %s %q at round %d with %d failures", b.State, b.Halt, b.Round, b.RemoteFileFailures)
			}
		})
	}
}

// TestAFileHaltThatCannotBeToldIsToldLater uses up the budget of a chain's member while
// its log takes no entry: the pull goes on, and the next one tells it.
func TestAFileHaltThatCannotBeToldIsToldLater(t *testing.T) {
	t.Parallel()
	fr := chainPullFake(chainPullView("shop", string(chain.StatusRunning), 1, 0, 0))
	fr.roundFileFunc = func(context.Context, string, string, int, string) (io.ReadCloser, error) { return nil, damagedCopy() }
	rt := chainPullRuntime(t, fr)
	seedServerChain(t, rt, "shop")
	b := chainBinding(t, rt, "shop")
	b.RemoteFileFailures = catchUpFailureBudget - 1
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
	fillLogLeavingRoom(t, rt, "shop", 0)
	pullRounds(t, rt, "shop")
	if b := chainBinding(t, rt, "shop"); b.RemoteFileFailures != catchUpFailureBudget || b.State != store.StateActive || len(haltEntries(t, rt, "shop")) != 0 {
		t.Fatalf("with a full log: %s with %d failures, want nothing claimed to be told", b.State, b.RemoteFileFailures)
	}
	freeLogRoom(t, rt, "shop")
	pullRounds(t, rt, "shop")
	if b := chainBinding(t, rt, "shop"); b.State != store.StateNeedsYou || b.Halt == "" || len(haltEntries(t, rt, "shop")) != 1 {
		t.Errorf("with room again: %s %q, want the halt told", b.State, b.Halt)
	}
}
