package relevo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// splitRemote answers the collection from a fake of its own, as no fake takes calls from
// two sides at once.
type splitRemote struct {
	*fakeRemote
	kept *keptServer
}

func (s splitRemote) Unconfirmed(ctx context.Context, server string) ([]remote.UnconfirmedRound, error) {
	return s.kept.Unconfirmed(ctx, server)
}

func (s splitRemote) RoundManifest(ctx context.Context, server, binding string, round int) (remote.Manifest, error) {
	return s.kept.RoundManifest(ctx, server, binding, round)
}

func (s splitRemote) RoundContent(ctx context.Context, server, binding string, round int, hash string, from int64) (io.ReadCloser, error) {
	return s.kept.RoundContent(ctx, server, binding, round, hash, from)
}

// TestTheReportIsDeliveredWhileAFileIsFetched runs the daemon against a server whose
// large file never ends: the report of the round that closes meanwhile still arrives.
func TestTheReportIsDeliveredWhileAFileIsFetched(t *testing.T) {
	rt, k, _ := keptRound(t)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	k.contentFunc = func(string, int64) (io.ReadCloser, error) {
		once.Do(func() { close(started) })
		return io.NopCloser(readerFunc(func([]byte) (int, error) {
			<-release
			return 0, io.ErrUnexpectedEOF
		})), nil
	}
	fr := &fakeRemote{}
	rt.Remote = splitRemote{fakeRemote: fr, kept: k}
	fr.roundFileFunc = func(_ context.Context, _, _ string, _ int, kind string) (io.ReadCloser, error) {
		select {
		case <-started:
		default:
			return nil, client.ErrUnreachable
		}
		if kind == "report" {
			return io.NopCloser(bytes.NewReader([]byte("round 2\n"))), nil
		}
		return nil, notFound(kind)
	}
	fr.getBindingResp = remote.BindingView{
		Name: "api", State: string(store.StateActive), Round: 3, RoundState: remote.RoundClosed, ClosedRound: 2,
		ResultCommit: k.manifest.Commits[0],
	}

	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- NewDaemon(rt, 20*time.Millisecond).Run(ctx) }()
	deadline := time.Now().Add(30 * time.Second)
	for {
		entries, err := rt.Store.ReadLog("api")
		if err != nil {
			t.Fatal(err)
		}
		if HasEntry(entries, 2, store.DirToMasterMind, store.KindReport) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the report of round 2 waits for a file of round 1")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	close(release)
	if err := <-ended; err != nil {
		t.Errorf("Run = %v", err)
	}
	if len(k.confirmed) != 0 {
		t.Errorf("confirmed %+v", k.confirmed)
	}
}

// TestAServerHasOnePassAtATime pins when a pass starts: never beside another of the same
// server, at once after a close, and otherwise once in a while. A pass that panics ends
// nothing but itself.
func TestAServerHasOnePassAtATime(t *testing.T) {
	t.Parallel()
	rt, _, _ := keptRound(t)
	other := remoteBinding("mars")
	other.Name, other.CWD, other.Repo, other.Branch = "web", t.TempDir(), t.TempDir(), "relevo/web"
	if err := rt.Store.Save(other); err != nil {
		t.Fatal(err)
	}
	now := baseTime
	rt.Now = func() time.Time { return now }

	var l collectLoop
	block := make(chan struct{})
	passes := make(chan string, 10)
	pass := func(_ context.Context, _ Runtime, server string) (int, error) {
		passes <- server
		if server == "zen" {
			<-block
		}
		if server == "mars" {
			panic("mars")
		}
		return 1, nil
	}
	begin := func(closed ...string) {
		m := map[string]bool{}
		for _, s := range closed {
			m[s] = true
		}
		l.begin(context.Background(), rt, m, pass)
	}
	seen := func(want map[string]int) {
		t.Helper()
		got := map[string]int{}
		for len(passes) > 0 {
			got[<-passes]++
		}
		for _, s := range []string{"zen", "mars"} {
			if got[s] != want[s] {
				t.Errorf("passes = %v, want %v", got, want)
			}
		}
	}
	idle := func(server string) {
		t.Helper()
		for range 1000 {
			l.mu.Lock()
			busy := l.busy[server]
			l.mu.Unlock()
			if !busy {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("the pass over %s did not end", server)
	}

	begin()
	idle("mars")
	now = now.Add(2 * collectEvery)
	begin("zen", "mars")
	idle("mars")
	close(block)
	l.wg.Wait()
	seen(map[string]int{"zen": 1, "mars": 2})

	now = now.Add(collectEvery / 2)
	begin()
	l.wg.Wait()
	seen(map[string]int{"zen": 1})
	begin()
	l.wg.Wait()
	seen(map[string]int{})
	now = now.Add(2 * collectEvery)
	begin()
	l.wg.Wait()
	seen(map[string]int{"zen": 1, "mars": 1})
	begin("zen")
	l.wg.Wait()
	seen(map[string]int{"zen": 1})

	rt.Remote = nil
	now = now.Add(2 * collectEvery)
	begin("zen")
	l.wg.Wait()
	seen(map[string]int{})
}

// TestAProblemThatStaysIsLoggedOnce has a server that refuses every pass, as one does whose
// client this machine is not: the log says so once, and again when the reason is another
// or the server answered in between.
func TestAProblemThatStaysIsLoggedOnce(t *testing.T) {
	rt, _, _ := keptRound(t)
	now := baseTime
	rt.Now = func() time.Time { return now }
	var logged bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(was)

	var l collectLoop
	for i, step := range []struct {
		err  error
		says string
	}{
		{errors.New("unknown client"), "unknown client"},
		{errors.New("unknown client"), ""},
		{client.ErrUnreachable, client.ErrUnreachable.Error()},
		{client.ErrUnreachable, ""},
		{nil, ""},
		{client.ErrUnreachable, client.ErrUnreachable.Error()},
	} {
		logged.Reset()
		l.begin(context.Background(), rt, nil, func(context.Context, Runtime, string) (int, error) { return 0, step.err })
		l.wg.Wait()
		if got := logged.String(); step.says == "" && got != "" || !strings.Contains(got, step.says) {
			t.Errorf("pass %d logged %q, want %q", i+1, got, step.says)
		}
		now = now.Add(collectEvery)
	}
}

// TestACloseThatCameHomeHasItsServerAskedAtOnce pins what the daemon's tick leaves for
// the next pass: the server a round was just brought home from, and no other.
func TestACloseThatCameHomeHasItsServerAskedAtOnce(t *testing.T) {
	t.Parallel()
	rt, k, _ := undeliveredRound(t)
	changeBinding(t, rt, func(b *store.Binding) { b.Round = 1 })
	k.getBindingResp = remote.BindingView{Name: "api", Round: 1, RoundState: remote.RoundRunning}
	d := NewDaemon(rt, time.Second)
	tick := func() {
		t.Helper()
		if err := d.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if tick(); len(d.closed) != 0 {
		t.Errorf("while the round runs the daemon names %v as closed", d.closed)
	}
	k.getBindingResp.RoundState, k.getBindingResp.ClosedRound = remote.RoundClosed, 1
	k.getBindingResp.ResultCommit = k.manifest.Commits[0]
	k.roundFileFunc = func(_ context.Context, _, _ string, _ int, kind string) (io.ReadCloser, error) {
		if kind == "report" {
			return io.NopCloser(bytes.NewReader([]byte("the report\n"))), nil
		}
		return nil, notFound(kind)
	}
	if tick(); len(d.closed) != 1 || !d.closed["zen"] {
		t.Errorf("after the close came home the daemon names %v, want zen", d.closed)
	}
}

// TestAConfiguredServerIsAskedToo has a server this machine never used, whose admin may
// have given it a lost machine's rounds. That it cannot be reached is nobody's concern.
func TestAConfiguredServerIsAskedToo(t *testing.T) {
	t.Parallel()
	rt, _, _ := keptRound(t)
	if from, err := collectFrom(rt); err != nil || !slices.Equal(from, []string{"zen"}) {
		t.Errorf("without a config: %v, %v, want zen", from, err)
	}
	rt.Config = auditStore(t)
	entry := `{"url":"https://10.0.0.1:7777","fingerprint":"sha256:` + strings.Repeat("a", 64) + `"}`
	putConfig(t, rt, config.Servers, `{"mars":`+entry+`,"zen":`+entry+`}`)
	if from, err := collectFrom(rt); err != nil || !slices.Equal(from, []string{"mars", "zen"}) {
		t.Errorf("collectFrom = %v, %v, want both once", from, err)
	}
	for _, server := range []string{"mars", "zen"} {
		if err := rt.Store.SetCollectProblem(server, &store.CollectProblem{Reason: "unreachable", Since: baseTime}); err != nil {
			t.Fatal(err)
		}
	}
	rt.Now = func() time.Time { return baseTime.Add(2 * unreachableGrace) }
	if shown, err := uncollected(rt); err != nil || len(shown) != 1 || shown[0].Server != "zen" {
		t.Errorf("told of %+v, %v, want zen alone", shown, err)
	}
}

// TestARoundGivenToAMachineWithoutTheRepositoryWaits pins that nothing is confirmed until
// there is a clone to put the commits in, and which clones count: one of another
// repository and a bare one do not.
func TestARoundGivenToAMachineWithoutTheRepositoryWaits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rt, k, _ := keptRound(t)
	rt.Store = storetest.New(t)
	id, ok, err := RepoKey(ctx, rt.Git, k.repo)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	k.unconfirmedResp = []remote.UnconfirmedRound{{
		Binding: keptID, Name: "api", Round: 1, ClosedAt: baseTime, ClientBindingID: keptID,
		HandedOver: &remote.HandedOver{RepoID: id},
	}}
	bare := filepath.Join(t.TempDir(), id+".git")
	runGit(t, k.repo, "clone", "--bare", k.repo, bare)
	unrelated := t.TempDir()
	runGit(t, unrelated, "init")
	runGit(t, unrelated, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--allow-empty", "-m", "another root")
	for name, dir := range map[string]string{"bare": bare, "web": unrelated} {
		b := remoteBinding("mars")
		b.Name, b.CWD, b.Repo, b.Branch, b.RepoRef = name, dir, dir, "relevo/"+name, captureRepo(ctx, rt, dir)
		if err := rt.Store.Save(b); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := CollectServer(ctx, rt, "zen"); n != 0 || err == nil || !strings.Contains(err.Error(), "no clone") || len(k.confirmed) != 0 {
		t.Errorf("CollectServer = %d, %v, confirmed %+v", n, err, k.confirmed)
	}
	if _, err := rt.Store.Copy(keptHere(t, rt, keptID)); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a binding was made without a repository: %v", err)
	}
}
