package relevo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/policy"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
	"github.com/fuad-daoud/relevo/internal/view"
)

// keptID is the record id of the server's copy of "api".
const keptID = "01SERVERCOPY"

// keptServer is a server that holds round 1 of "api" for this machine: a report, a
// large stream, one commit and the work left uncommitted on top of it.
type keptServer struct {
	*fakeRemote
	manifest remote.Manifest
	blobs    map[string][]byte
	repo     string
	git      *git.Client
}

func (k *keptServer) add(name string, body []byte) string {
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	k.blobs[hash] = body
	k.manifest.Files = append(k.manifest.Files, remote.ManifestFile{Name: name, Hash: hash, Bytes: int64(len(body)), MTime: baseTime})
	return hash
}

// commit adds a commit to the server's repository and returns it.
func (k *keptServer) commit(t *testing.T, file string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(k.repo, file), []byte(file+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, k.repo, "add", file)
	runGit(t, k.repo, "commit", "-m", file)
	return strings.TrimSpace(runGit(t, k.repo, "rev-parse", "HEAD"))
}

// keptRound is a machine that has delivered the report of round 1, and the server that
// still keeps the round.
func keptRound(t *testing.T) (Runtime, *keptServer, store.Binding) {
	t.Helper()
	rt, k, b := undeliveredRound(t)
	if err := rt.Store.AppendLog("api", store.LogEntry{
		TS: baseTime, Round: 1, Direction: store.DirToMasterMind, Kind: store.KindReport,
	}); err != nil {
		t.Fatal(err)
	}
	return rt, k, b
}

// undeliveredRound is keptRound before the report's log entry.
func undeliveredRound(t *testing.T) (Runtime, *keptServer, store.Binding) {
	t.Helper()
	repo, seed := newRemoteClientRepo(t, "api")
	serverRepo := t.TempDir()
	runGit(t, serverRepo, "clone", repo, ".")

	st := storetest.New(t)
	b := remoteBinding("zen")
	b.Repo, b.CWD, b.Round = repo, repo, 2
	b.Builder.LastKnown = seed
	b.Link = &store.RemoteLink{ID: keptID}
	if err := st.Save(b); err != nil {
		t.Fatal(err)
	}

	g := git.NewClient("git", 20*time.Second, git.DefaultMaxPatchBytes)
	k := &keptServer{fakeRemote: &fakeRemote{}, blobs: map[string][]byte{}, repo: serverRepo, git: g}
	k.manifest = remote.Manifest{
		Binding: keptID, Round: 1, ClosedAt: baseTime,
		Row:    json.RawMessage(`{"Number":1,"Outcome":"reported"}`),
		Events: []json.RawMessage{json.RawMessage(`{"kind":"report"}`)},
	}
	k.add("001-report.md", []byte("the report\n"))
	k.add("001-runner.jsonl", bytes.Repeat([]byte("{\"type\":\"assistant\"}\n"), 5000))
	k.add(`001-builder/shot 12:30 a\b.png`, []byte("a name that is ordinary here\n"))
	head := k.commit(t, "result.txt")
	work := k.commit(t, "unfinished.txt")
	k.manifest.Commits, k.manifest.DirtyCommit = []string{head}, work
	k.keepRefs(t)

	k.manifestFunc = func(string, int) (remote.Manifest, error) { return k.manifest, nil }
	k.contentFunc = func(hash string, from int64) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(k.blobs[hash][from:])), nil
	}
	k.roundBundleFunc = func(ctx context.Context, _, _ string, round int, since string) (io.ReadCloser, error) {
		refs := []string{remote.RoundHeadRef(keptID, round)}
		if k.manifest.DirtyCommit != "" {
			refs = append(refs, remote.RoundWorkRef(keptID, round))
		}
		snap, err := remote.NewBundleTransport(g, t.TempDir()).Snapshot(ctx, serverRepo, refs, since)
		if errors.Is(err, remote.ErrSinceUnknown) {
			return nil, staleBase()
		}
		return snap.Body, err
	}
	id, err := st.RecordID("api")
	if err != nil {
		t.Fatal(err)
	}
	k.unconfirmedResp = []remote.UnconfirmedRound{{Binding: keptID, Name: "api", Round: 1, ClosedAt: baseTime, ClientBindingID: id}}
	rt := Runtime{
		Store: st, Remote: k, Git: g, Transport: remote.NewBundleTransport(g, t.TempDir()),
		Now: func() time.Time { return baseTime }, DiskFree: plentyDisk,
	}
	return rt, k, b
}

func (k *keptServer) keepRefs(t *testing.T) {
	t.Helper()
	m := k.manifest
	runGit(t, k.repo, "update-ref", remote.RoundHeadRef(keptID, m.Round), m.Commits[len(m.Commits)-1])
	runGit(t, k.repo, "update-ref", remote.RoundWorkRef(keptID, m.Round), m.DirtyCommit)
}

// requireCollected checks that this machine holds all of the server's round.
func requireCollected(t *testing.T, rt Runtime, k *keptServer, repo string) {
	t.Helper()
	for _, f := range k.manifest.Files {
		if ok, err := rt.Store.HasSaved(f.Hash); err != nil || !ok {
			t.Errorf("%s is not here: %v, %v", f.Name, ok, err)
		}
	}
	id, err := rt.Store.RecordID("api")
	if err != nil {
		t.Fatal(err)
	}
	files, err := rt.Store.SavedFiles(id)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Name)
	}
	for _, want := range []string{"001-report.md", "001-runner.jsonl", "001-server-round.json", `001-builder/shot 12:30 a\b.png`} {
		if !slices.Contains(names, want) {
			t.Errorf("the index names %q, want %s among them", names, want)
		}
	}
	for ref, sha := range keptRefs(k.manifest) {
		if got := strings.TrimSpace(runGit(t, repo, "rev-parse", ref)); got != sha {
			t.Errorf("%s = %s, want %s", ref, got, sha)
		}
		runGit(t, repo, "rev-list", "--objects", "--quiet", sha)
	}
}

func TestCollectTakesAllOfARoundAndConfirmsItsManifest(t *testing.T) {
	t.Parallel()
	rt, k, b := keptRound(t)

	n, err := CollectServer(context.Background(), rt, "zen")
	if err != nil || n != 1 {
		t.Fatalf("CollectServer = %d, %v, want 1 round", n, err)
	}
	requireCollected(t, rt, k, b.Repo)

	inst, err := installation.Load(rt.Store.Root())
	if err != nil {
		t.Fatal(err)
	}
	want := remote.ConfirmRequest{Manifest: k.manifest.Hash(), HeldBy: []string{inst.ID}, Machines: 1}
	if len(k.confirmed) != 1 || k.confirmed[0].Manifest != want.Manifest || !slices.Equal(k.confirmed[0].HeldBy, want.HeldBy) || k.confirmed[0].Machines != 1 {
		t.Errorf("confirmed %+v, want %+v", k.confirmed, want)
	}
	// The answer to a confirmation can be lost, and then the server still waits.
	k.calls = nil
	if n, err := CollectServer(context.Background(), rt, "zen"); err != nil || n != 1 {
		t.Fatalf("the second CollectServer = %d, %v, want 1 round", n, err)
	}
	if n := countCalls(k.fakeRemote, "RoundContent:") + countCalls(k.fakeRemote, "RoundBundle:"); n != 0 {
		t.Errorf("a round that is here was fetched again: %v", k.calls)
	}
}

// TestARoundIsCollectedThoughTheLastKnownCommitIsNotHere pins a repository that was cloned
// again, or whose branch never came: no bundle can start at a commit that is not there, so
// the collection asks for all of the round, and needs one pass.
func TestARoundIsCollectedThoughTheLastKnownCommitIsNotHere(t *testing.T) {
	t.Parallel()
	for _, unfinished := range []bool{true, false} {
		t.Run(fmt.Sprintf("uncommitted work %v", unfinished), func(t *testing.T) {
			t.Parallel()
			rt, k, b := keptRound(t)
			head := k.manifest.Commits[0]
			changeBinding(t, rt, func(b *store.Binding) { b.Builder.LastKnown = head })
			if !unfinished {
				k.manifest.DirtyCommit = ""
				runGit(t, k.repo, "update-ref", "-d", remote.RoundWorkRef(keptID, 1))
			}
			if n, err := CollectServer(context.Background(), rt, "zen"); err != nil || n != 1 || len(k.confirmed) != 1 {
				t.Fatalf("CollectServer = %d, %v with %d confirmations, want the round", n, err, len(k.confirmed))
			}
			requireCollected(t, rt, k, b.Repo)
		})
	}
}

// TestARoundThatCameAndWentMeanwhileGetsTheServersRow pins the history of a round this
// machine has no entry of: what the server knows of it, but not that it ran here.
func TestARoundThatCameAndWentMeanwhileGetsTheServersRow(t *testing.T) {
	t.Parallel()
	rt, k, _ := keptRound(t)
	changeBinding(t, rt, func(b *store.Binding) { b.Round = 3 })
	k.unconfirmedResp[0].Round = 2
	k.manifest = remote.Manifest{
		Binding: keptID, Round: 2, ClosedAt: baseTime,
		Row: json.RawMessage(`{"Number":2,"Outcome":"halted","Candidate":"claude/test/m","StartKind":"local"}`),
	}
	if n, err := CollectServer(context.Background(), rt, "zen"); err != nil || n != 1 {
		t.Fatalf("CollectServer = %d, %v, want 1 round", n, err)
	}
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	rounds, err := d.Rounds(k.unconfirmedResp[0].ClientBindingID)
	if err != nil || len(rounds) != 2 {
		t.Fatalf("rounds = %+v, %v, want 2", rounds, err)
	}
	if got := rounds[1]; got.Number != 2 || got.Outcome != "halted" || got.StartKind != nil {
		t.Errorf("round 2 = %+v, want the server's outcome and no local start", got)
	}
}

// TestKilledWhileCollectingConfirmsNothing ends the collection after each of its steps,
// and in the middle of a file. Nothing is confirmed then, and the next pass finishes
// with what had arrived.
func TestKilledWhileCollectingConfirmsNothing(t *testing.T) {
	t.Parallel()
	errKilled := errors.New("killed")
	for _, at := range []string{"manifest", "files", "commits", "rows"} {
		t.Run("after the "+at, func(t *testing.T) {
			t.Parallel()
			rt, k, b := keptRound(t)
			c := roundCollector{rt: rt, server: "zen", me: "laptop", step: func(name string) error {
				if name == at {
					return errKilled
				}
				return nil
			}}
			if n, err := c.run(context.Background()); !errors.Is(err, errKilled) || n != 0 {
				t.Fatalf("run = %d, %v, want it killed", n, err)
			}
			if len(k.confirmed) != 0 {
				t.Fatalf("confirmed %+v before the end", k.confirmed)
			}
			c.step = nil
			if n, err := c.run(context.Background()); err != nil || n != 1 {
				t.Fatalf("the next run = %d, %v, want 1 round", n, err)
			}
			requireCollected(t, rt, k, b.Repo)
			if len(k.confirmed) != 1 {
				t.Errorf("confirmations = %+v, want one", k.confirmed)
			}
		})
	}
	t.Run("in a file", func(t *testing.T) {
		t.Parallel()
		rt, k, b := keptRound(t)
		whole := k.contentFunc
		ctx, kill := context.WithCancel(context.Background())
		k.contentFunc = func(hash string, from int64) (io.ReadCloser, error) {
			if len(k.blobs[hash]) < 1000 {
				return whole(hash, from)
			}
			return io.NopCloser(io.MultiReader(bytes.NewReader(k.blobs[hash][from:700]), readerFunc(func([]byte) (int, error) {
				kill()
				return 0, fmt.Errorf("%w: %w", client.ErrUnreachable, context.Canceled)
			}))), nil
		}
		if n, err := CollectServer(ctx, rt, "zen"); err == nil || n != 0 || len(k.confirmed) != 0 {
			t.Fatalf("CollectServer = %d, %v with %d confirmations, want none", n, err, len(k.confirmed))
		}
		if p, err := rt.Store.CollectProblems(); err != nil || len(p) != 0 {
			t.Errorf("a pass that was ended blames the server: %+v, %v", p, err)
		}
		k.contentFunc, k.calls = whole, nil
		if n, err := CollectServer(context.Background(), rt, "zen"); err != nil || n != 1 {
			t.Fatalf("the next CollectServer = %d, %v, want 1 round", n, err)
		}
		requireCollected(t, rt, k, b.Repo)
		if n := countCalls(k.fakeRemote, "RoundContent:zen:"+keptID+":1:"+k.manifest.Files[1].Hash+":700"); n != 1 {
			t.Errorf("the file did not go on from where it stopped: %v", k.calls)
		}
	})
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// TestABrokenTransferGoesOnInOnePass pins that a line which breaks again and again
// costs no more than the pieces, and that one which brings nothing ends the pass.
func TestABrokenTransferGoesOnInOnePass(t *testing.T) {
	t.Parallel()
	rt, k, b := keptRound(t)
	const piece = 30_000
	broken := func(body []byte) io.ReadCloser {
		return io.NopCloser(io.MultiReader(bytes.NewReader(body), readerFunc(func([]byte) (int, error) {
			return 0, client.ErrUnreachable
		})))
	}
	k.contentFunc = func(hash string, from int64) (io.ReadCloser, error) {
		body := k.blobs[hash][from:]
		return broken(body[:min(piece, len(body))]), nil
	}
	if n, err := CollectServer(context.Background(), rt, "zen"); err != nil || n != 1 {
		t.Fatalf("CollectServer = %d, %v, want 1 round", n, err)
	}
	requireCollected(t, rt, k, b.Repo)
	stream := k.manifest.Files[1]
	if n, want := countCalls(k.fakeRemote, "RoundContent:zen:"+keptID+":1:"+stream.Hash), int(stream.Bytes/piece)+1; n != want {
		t.Errorf("pieces = %d, want %d", n, want)
	}

	rt, k, _ = keptRound(t)
	k.contentFunc = func(string, int64) (io.ReadCloser, error) { return broken(nil), nil }
	if n, err := CollectServer(context.Background(), rt, "zen"); !errors.Is(err, client.ErrUnreachable) || n != 0 {
		t.Errorf("a line that brings nothing = %d, %v, want ErrUnreachable", n, err)
	}
	k.contentFunc = func(string, int64) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("")), nil }
	if n, err := CollectServer(context.Background(), rt, "zen"); !errors.Is(err, io.ErrUnexpectedEOF) || n != 0 {
		t.Errorf("an empty answer = %d, %v, want ErrUnexpectedEOF", n, err)
	}
	if len(k.confirmed) != 0 {
		t.Errorf("confirmed %+v", k.confirmed)
	}
}

// TestWrongContentsAreNeverConfirmed pins the check by hash, and that the next pass asks
// for the file from its start.
func TestWrongContentsAreNeverConfirmed(t *testing.T) {
	t.Parallel()
	rt, k, b := keptRound(t)
	whole := k.contentFunc
	k.contentFunc = func(hash string, from int64) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("x"), len(k.blobs[hash])-int(from)))), nil
	}
	if n, err := CollectServer(context.Background(), rt, "zen"); err == nil || n != 0 || len(k.confirmed) != 0 {
		t.Fatalf("CollectServer = %d, %v with %d confirmations, want it refused", n, err, len(k.confirmed))
	}
	k.contentFunc = whole
	for range k.manifest.Files {
		// Each pass meets the next file that arrived wrong.
		if n, _ := CollectServer(context.Background(), rt, "zen"); n == 1 {
			break
		}
	}
	requireCollected(t, rt, k, b.Repo)
	if len(k.confirmed) != 1 {
		t.Errorf("confirmations = %d, want 1", len(k.confirmed))
	}
}

// TestAManifestThatLeadsOutIsRefused pins that nothing a server names is trusted: not a
// name, a hash, a commit, nor whose round it is.
func TestAManifestThatLeadsOutIsRefused(t *testing.T) {
	t.Parallel()
	good := strings.Repeat("a", 64)
	file := func(name, hash string, size int64) func(*remote.Manifest) {
		return func(m *remote.Manifest) {
			m.Files = append(m.Files, remote.ManifestFile{Name: name, Hash: hash, Bytes: size})
		}
	}
	for name, spoil := range map[string]func(*remote.Manifest){
		"a name above the round":    file("001-out/../../x", good, 1),
		"an absolute name":          file("/etc/passwd", good, 1),
		"a name of another round":   file("002-report.md", good, 1),
		"a name of no round":        file("report.md", good, 1),
		"a name with a zero byte":   file("001-out/x\x00", good, 1),
		"a hash that is a path":     file("001-x", "../../"+good[:58], 1),
		"a short hash":              file("001-x", "ab", 1),
		"a size below nothing":      file("001-x", good, -1),
		"a file twice":              file("001-report.md", good, 1),
		"a commit that is a switch": func(m *remote.Manifest) { m.Commits = append(m.Commits, "--all") },
		"work that is a ref":        func(m *remote.Manifest) { m.DirtyCommit = "refs/heads/main" },
		"another binding":           func(m *remote.Manifest) { m.Binding = "01OTHER" },
		"another round":             func(m *remote.Manifest) { m.Round = 2 },
		"parts that are not JSON":   func(m *remote.Manifest) { m.Row = json.RawMessage("{") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, k, _ := keptRound(t)
			spoil(&k.manifest)
			if n, err := CollectServer(context.Background(), rt, "zen"); err == nil || n != 0 {
				t.Fatalf("CollectServer = %d, %v, want it refused", n, err)
			}
			if n := countCalls(k.fakeRemote, "RoundContent:") + countCalls(k.fakeRemote, "RoundBundle:") + len(k.confirmed); n != 0 {
				t.Errorf("calls = %v, want nothing fetched or confirmed", k.calls)
			}
			problems, err := rt.Store.CollectProblems()
			if err != nil || len(problems) != 1 || problems[0].Server != "zen" || problems[0].Binding != "api" || problems[0].Round != 1 {
				t.Errorf("problems = %+v, %v, want one about round 1 of api", problems, err)
			}
		})
	}
}

// TestOnlyItsOwnRoundsAreCollected pins which of the rounds a server names are this
// machine's to take.
func TestOnlyItsOwnRoundsAreCollected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		change  func(t *testing.T, rt Runtime, k *keptServer)
		want    int
		wantErr string
	}{
		{"another machine's", func(_ *testing.T, _ Runtime, k *keptServer) {
			k.unconfirmedResp[0].ClientInstallation = "01ANOTHERMACHINE"
		}, 0, ""},
		{"a report that is still to come", func(t *testing.T, rt Runtime, k *keptServer) {
			changeBinding(t, rt, func(b *store.Binding) { b.Round = 1 })
			k.manifestFunc = func(string, int) (remote.Manifest, error) {
				t.Error("the round was asked for before its report was delivered")
				return k.manifest, nil
			}
		}, 0, ""},
		{"a done binding's open round", func(t *testing.T, rt Runtime, _ *keptServer) {
			changeBinding(t, rt, func(b *store.Binding) { b.Round, b.State = 1, store.StateDone })
		}, 1, ""},
		{"a copy the server knows only by name", func(_ *testing.T, _ Runtime, k *keptServer) {
			k.unconfirmedResp[0].ClientBindingID = ""
		}, 1, ""},
		{"a name this machine does not have", func(_ *testing.T, _ Runtime, k *keptServer) {
			k.unconfirmedResp[0].ClientBindingID, k.unconfirmedResp[0].Name = "", "web"
		}, 0, "no binding"},
		{"a copy this machine does not have", func(_ *testing.T, _ Runtime, k *keptServer) {
			k.unconfirmedResp[0].ClientBindingID = "01NOBODY"
		}, 0, "no binding"},
		{"a binding linked to another copy", func(t *testing.T, rt Runtime, _ *keptServer) {
			changeBinding(t, rt, func(b *store.Binding) { b.Link = &store.RemoteLink{ID: "01OTHERCOPY"} })
		}, 0, "not a copy"},
		{"a binding of another server", func(t *testing.T, rt Runtime, _ *keptServer) {
			changeBinding(t, rt, func(b *store.Binding) { b.Link, b.Builder.Server = nil, "mars" })
		}, 0, "not a copy"},
		{"an id that is a path", func(_ *testing.T, _ Runtime, k *keptServer) {
			k.unconfirmedResp[0].Binding = "../x"
		}, 0, "no binding"},
		{"a round that is still written", func(_ *testing.T, _ Runtime, k *keptServer) {
			k.manifestFunc = nil
			k.manifestErr = &client.HTTPError{Status: 409, Body: remote.ErrorBody{Code: remote.CodeRoundNotSettled}}
		}, 0, ""},
		{"a round that changed meanwhile", func(_ *testing.T, _ Runtime, k *keptServer) {
			k.confirmErr = &client.HTTPError{Status: 409, Body: remote.ErrorBody{Code: remote.CodeManifestChanged}}
		}, 0, ""},
		{"a confirmation that is refused", func(_ *testing.T, _ Runtime, k *keptServer) {
			k.confirmErr = &client.HTTPError{Status: 500, Body: remote.ErrorBody{Message: "boom"}}
		}, 0, "boom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt, k, _ := keptRound(t)
			tc.change(t, rt, k)
			n, err := CollectServer(context.Background(), rt, "zen")
			if n != tc.want || (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("CollectServer = %d, %v, want %d and an error with %q", n, err, tc.want, tc.wantErr)
			}
		})
	}
}

func changeBinding(t *testing.T, rt Runtime, change func(*store.Binding)) {
	t.Helper()
	b, err := rt.Store.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	change(&b)
	if err := rt.Store.Save(b); err != nil {
		t.Fatal(err)
	}
}

// TestOneRoundThatFailsDoesNotHoldTheOthers pins that a round with a damaged file is
// told and the later ones still come, and that the sentence goes once it arrived.
func TestOneRoundThatFailsDoesNotHoldTheOthers(t *testing.T) {
	t.Parallel()
	rt, k, _ := keptRound(t)
	changeBinding(t, rt, func(b *store.Binding) { b.Round = 3 })
	second := k.unconfirmedResp[0]
	second.Round = 2
	k.unconfirmedResp = append(k.unconfirmedResp, second)
	k.manifestFunc = func(_ string, round int) (remote.Manifest, error) {
		if round == 1 {
			return k.manifest, nil
		}
		return remote.Manifest{Binding: keptID, Round: 2, ClosedAt: baseTime}, nil
	}
	whole := k.contentFunc
	k.contentFunc = func(string, int64) (io.ReadCloser, error) {
		return nil, &client.HTTPError{Status: 500, Body: remote.ErrorBody{Message: "the server cannot read its saved copy"}}
	}
	if n, err := CollectServer(context.Background(), rt, "zen"); n != 1 || err == nil {
		t.Fatalf("CollectServer = %d, %v, want round 2 alone", n, err)
	}
	shown, err := uncollected(rt)
	if err != nil || len(shown) != 1 || shown[0].Reason != "001-report.md: the server cannot read its saved copy" ||
		shown[0].Server != "zen" || shown[0].Binding != "api" || shown[0].Round != 1 {
		t.Errorf("uncollected = %+v, %v, want the file, round 1 of api on zen and the server's sentence at the first failure", shown, err)
	}
	k.contentFunc = whole
	if n, err := CollectServer(context.Background(), rt, "zen"); n != 2 || err != nil {
		t.Fatalf("CollectServer = %d, %v, want both", n, err)
	}
	if shown, err := uncollected(rt); err != nil || len(shown) != 0 {
		t.Errorf("uncollected = %+v, %v, want nothing left to tell", shown, err)
	}
}

// TestWorkThatCameLaterReplacesWhatWasFetched pins a round whose uncommitted work was
// written to between two passes: both commits are kept here.
func TestWorkThatCameLaterReplacesWhatWasFetched(t *testing.T) {
	t.Parallel()
	rt, k, b := keptRound(t)
	first := k.manifest.DirtyCommit
	if _, err := CollectServer(context.Background(), rt, "zen"); err != nil {
		t.Fatal(err)
	}
	runGit(t, k.repo, "reset", "--hard", k.manifest.Commits[0])
	k.manifest.DirtyCommit = k.commit(t, "later.txt")
	k.keepRefs(t)
	if n, err := CollectServer(context.Background(), rt, "zen"); err != nil || n != 1 {
		t.Fatalf("CollectServer = %d, %v, want 1 round", n, err)
	}
	requireCollected(t, rt, k, b.Repo)
	old := remote.RoundWorkRef(keptID, 1) + "-was-" + first[:12]
	if got := strings.TrimSpace(runGit(t, b.Repo, "rev-parse", old)); got != first {
		t.Errorf("%s = %s, want %s", old, got, first)
	}
}

// TestCommitsThatDoNotArriveAreNotConfirmed pins that a bundle without them, and a
// repository that is gone, end in a sentence.
func TestCommitsThatDoNotArriveAreNotConfirmed(t *testing.T) {
	t.Parallel()
	rt, k, b := keptRound(t)
	bundle := k.roundBundleFunc
	k.roundBundleFunc = func(context.Context, string, string, int, string) (io.ReadCloser, error) { return nil, nil }
	if _, err := CollectServer(context.Background(), rt, "zen"); err == nil || !strings.Contains(err.Error(), "did not arrive") {
		t.Errorf("no bundle = %v, want it to say that a commit did not arrive", err)
	}
	k.roundBundleFunc = func(context.Context, string, string, int, string) (io.ReadCloser, error) {
		return nil, client.ErrUnreachable
	}
	if _, err := CollectServer(context.Background(), rt, "zen"); !errors.Is(err, client.ErrUnreachable) {
		t.Errorf("a bundle that cannot be had = %v, want ErrUnreachable", err)
	}
	k.roundBundleFunc = bundle
	if err := os.RemoveAll(b.Repo); err != nil {
		t.Fatal(err)
	}
	if _, err := CollectServer(context.Background(), rt, "zen"); err == nil || !strings.Contains(err.Error(), b.Repo) {
		t.Errorf("no repository = %v, want it named", err)
	}
	changeBinding(t, rt, func(b *store.Binding) { b.Repo = "" })
	if _, err := CollectServer(context.Background(), rt, "zen"); err == nil || !strings.Contains(err.Error(), "names no repository") {
		t.Errorf("a binding without one = %v, want it said", err)
	}
	if len(k.confirmed) != 0 {
		t.Errorf("confirmed %+v", k.confirmed)
	}
}

// TestAnUnreachableServerIsToldAfterAWhile pins what a person sees of a server that
// cannot be asked: nothing for a blip, then the reason and since when, until it answers.
func TestAnUnreachableServerIsToldAfterAWhile(t *testing.T) {
	t.Parallel()
	rt, k, _ := keptRound(t)
	now := baseTime
	rt.Now = func() time.Time { return now }
	k.unconfirmedErr = fmt.Errorf("%w: dial zen", client.ErrUnreachable)
	for range 2 {
		if _, err := CollectServer(context.Background(), rt, "zen"); !errors.Is(err, client.ErrUnreachable) {
			t.Fatalf("CollectServer = %v, want ErrUnreachable", err)
		}
		now = now.Add(unreachableGrace / 2)
		if shown, err := uncollected(rt); err != nil || now.Sub(baseTime) < unreachableGrace && len(shown) != 0 {
			t.Errorf("after %s it is told: %+v, %v", now.Sub(baseTime), shown, err)
		}
	}
	rep, err := Status(context.Background(), rt)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Uncollected) != 1 || !rep.Uncollected[0].Since.Equal(baseTime) || !strings.Contains(rep.Uncollected[0].Reason, "dial zen") {
		t.Errorf("status tells %+v, want zen since %s", rep.Uncollected, baseTime)
	}
	k.unconfirmedErr = nil
	if _, err := CollectServer(context.Background(), rt, "zen"); err != nil {
		t.Fatal(err)
	}
	if shown, err := uncollected(rt); err != nil || len(shown) != 0 {
		t.Errorf("a server that answers again is still told: %+v, %v", shown, err)
	}
	k.unconfirmedErr = client.ErrUnknownServer
	old := store.CollectProblem{Binding: "api", Round: 1, Reason: "of a server that is gone", Since: baseTime}
	if err := errors.Join(rt.Store.SetCollectProblem("zen", &old), rt.Store.SetCollectUnsettled("zen", &old)); err != nil {
		t.Fatal(err)
	}
	if n, err := CollectServer(context.Background(), rt, "zen"); n != 0 || err != nil {
		t.Errorf("a server that was taken out of the config = %d, %v, want nothing", n, err)
	}
	if left, err := rt.Store.CollectProblems(); err != nil || len(left) != 0 {
		t.Errorf("a server that was taken out of the config is still told: %+v, %v", left, err)
	}
	rt.Remote = nil
	if _, err := CollectServer(context.Background(), rt, "zen"); !errors.Is(err, ErrRemoteUnavailable) {
		t.Errorf("no client = %v, want ErrRemoteUnavailable", err)
	}
	if shown, err := uncollected(rt); err != nil || shown != nil {
		t.Errorf("uncollected on a machine that asks nobody = %+v, %v", shown, err)
	}
}

// TestARoundThatNeverSettlesIsToldAfterADay pins a round that its server goes on writing
// to, or that still runs here: it is nothing for a day, then a person reads whose round it
// is and why, also when the server was out of reach in between, and nothing once it came.
func TestARoundThatNeverSettlesIsToldAfterADay(t *testing.T) {
	t.Parallel()
	refuse := func(code remote.Code) error {
		return &client.HTTPError{Status: 409, Body: remote.ErrorBody{Code: code, Message: "its gate is running"}}
	}
	for name, hold := range map[string]func(k *keptServer, held bool){
		"not settled": func(k *keptServer, held bool) {
			k.manifestFunc = func(string, int) (remote.Manifest, error) {
				if held {
					return remote.Manifest{}, refuse(remote.CodeRoundNotSettled)
				}
				return k.manifest, nil
			}
		},
		"changed": func(k *keptServer, held bool) {
			if k.confirmErr = nil; held {
				k.confirmErr = refuse(remote.CodeManifestChanged)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, k, _ := keptRound(t)
			now := baseTime
			rt.Now = func() time.Time { return now }
			pass := func(at time.Duration, want int) []store.CollectProblem {
				t.Helper()
				now = baseTime.Add(at)
				if n, err := CollectServer(context.Background(), rt, "zen"); n != want || err != nil && k.unconfirmedErr == nil {
					t.Fatalf("after %s CollectServer = %d, %v, want %d", at, n, err, want)
				}
				rep, err := Status(context.Background(), rt)
				if err != nil {
					t.Fatal(err)
				}
				return rep.Uncollected
			}
			hold(k, true)
			for _, at := range []time.Duration{0, 12 * time.Hour, unsettledGrace - time.Minute} {
				if told := pass(at, 0); len(told) != 0 {
					t.Errorf("after %s it is told already: %+v", at, told)
				}
				k.unconfirmedErr = fmt.Errorf("%w: dial zen", client.ErrUnreachable)
				if told := pass(at, 0); len(told) != 0 {
					t.Errorf("after %s a blip is told: %+v", at, told)
				}
				k.unconfirmedErr = nil
			}
			want := []store.CollectProblem{{Server: "zen", Binding: "api", Round: 1, Reason: "its gate is running", Since: baseTime, Unsettled: true}}
			if told := pass(unsettledGrace, 0); !slices.Equal(told, want) {
				t.Errorf("after a day status tells %+v, want %+v", told, want)
			}
			hold(k, false)
			if told := pass(unsettledGrace+time.Minute, 1); len(told) != 0 {
				t.Errorf("a round that came is still told: %+v", told)
			}
		})
	}
}

// TestARoundOverTheFileLimitIsCollectedToo takes a reader's round that is larger than
// policy.artifact_max_mb: its report is delivered, the binding halts and says that the
// files are saved, and then they are.
func TestARoundOverTheFileLimitIsCollectedToo(t *testing.T) {
	t.Parallel()
	rt, k, _ := undeliveredRound(t)
	big := k.add("001-reviewer/big.bin", bytes.Repeat([]byte("0123456789abcdef"), 2<<16))
	changeBinding(t, rt, func(b *store.Binding) {
		b.Round, b.Role, b.Shape = 1, "reviewer", store.ShapeReader
	})
	closed := readerClosedRemote()
	k.getBindingResp, k.roundArtifactFunc, k.roundFileFunc = closed.getBindingResp, closed.roundArtifactFunc, closed.roundFileFunc
	// A reader has no branch that comes with its report.
	commits := k.roundBundleFunc
	k.roundBundleFunc = nil
	k.roundArtifactsResp = closed.roundArtifactsResp
	k.roundArtifactsResp.Files = []remote.ArtifactFile{{Rel: "findings.md", Size: 13}, {Rel: "big.bin", Size: 2 << 20}}
	mb := 1
	rt.Policy = policy.Policy{ArtifactMaxMB: &mb}

	if n, err := CollectServer(context.Background(), rt, "zen"); err != nil || n != 0 {
		t.Fatalf("CollectServer before the report = %d, %v, want nothing yet", n, err)
	}
	if err := NewDaemon(rt, time.Second).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	k.roundBundleFunc = commits
	b, err := rt.Store.Load("api")
	if err != nil {
		t.Fatal(err)
	}
	if want := view.ArtifactCapReason(13+2<<20, 1<<20); b.State != store.StateNeedsYou || !strings.Contains(b.Halt, want) || b.Round != 2 {
		t.Errorf("binding = %s %q at round %d, want it halted with %q after round 1", b.State, b.Halt, b.Round, want)
	}
	if n, err := CollectServer(context.Background(), rt, "zen"); err != nil || n != 1 {
		t.Fatalf("CollectServer = %d, %v, want the round", n, err)
	}
	if ok, err := rt.Store.HasSaved(big); err != nil || !ok {
		t.Errorf("the large file is not here: %v, %v", ok, err)
	}
}
