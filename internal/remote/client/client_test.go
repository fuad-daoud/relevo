package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/candidate"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/roles"
	"github.com/fuad-daoud/relevo/internal/store"
)

func TestWhoAmIPinned(t *testing.T) {
	cl, fix := startTestServer(t)

	who, err := cl.WhoAmI(context.Background(), "zen")
	if err != nil {
		t.Fatalf("WhoAmI: %v", err)
	}
	if who.ID != remote.IDOf(fix.kp.Public) {
		t.Fatalf("whoami id = %q, want %q", who.ID, remote.IDOf(fix.kp.Public))
	}
	if who.Label != "alice" {
		t.Fatalf("whoami label = %q, want 'alice'", who.Label)
	}
}

func TestServerErrors(t *testing.T) {
	_, fix := startTestServer(t)
	unenrolled := generateKey(t)

	tests := []struct {
		name       string
		client     *client.Client
		server     string
		wantErr    error
		wantStatus int
		wantCode   remote.Code
	}{
		{name: "unknown server", client: fix.cl, server: "unknown-server", wantErr: client.ErrUnknownServer},
		{name: "pinned fingerprint mismatch", client: client.New(pinnedServers(fix.ts.URL, "sha256:"+strings.Repeat("0", 64)), fix.kp, time.Now), server: "zen", wantErr: client.ErrCertChanged},
		{name: "closed port", client: closedPortClient(t, fix.kp), server: "closed", wantErr: client.ErrUnreachable},
		{name: "not enrolled", client: client.New(pinnedServers(fix.ts.URL, fix.fingerprint), unenrolled, time.Now), server: "zen", wantStatus: 401, wantCode: remote.CodeNotEnrolled},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.client.WhoAmI(context.Background(), tc.server)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("WhoAmI got %v, want %v", err, tc.wantErr)
				}
				return
			}
			var httpErr *client.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("got error %T (%v), want *HTTPError", err, err)
			}
			if httpErr.Status != tc.wantStatus {
				t.Fatalf("http status = %d, want %d", httpErr.Status, tc.wantStatus)
			}
			if httpErr.Body.Code != tc.wantCode {
				t.Fatalf("error code = %q, want %q", httpErr.Body.Code, tc.wantCode)
			}
		})
	}
}

func TestCreateStartFilesBundleConfirm(t *testing.T) {
	cl, fix := startTestServer(t)
	ctx := context.Background()
	clientDir, headSHA, repoID := initClientRepo(t, fix.gitClient)

	view, err := cl.CreateBinding(ctx, "zen", remote.CreateBindingRequest{Name: "api", RepoID: repoID, BaseCommit: headSHA})
	if err != nil {
		t.Fatalf("CreateBinding: %v", err)
	}
	if view.Name != "api" {
		t.Fatalf("binding name = %q, want api", view.Name)
	}

	startView, err := startRemoteRound(t, ctx, cl, fix, clientDir, headSHA, "api", roundSettings(t, "builder", "plan-executor"))
	if err != nil {
		t.Fatalf("StartRound: %v", err)
	}
	if startView.RoundState != remote.RoundRunning {
		t.Fatalf("startView RoundState = %q, want %q", startView.RoundState, remote.RoundRunning)
	}

	st, b := serverBinding(t, fix, "api")
	commitServerResult(t, b.Worktree)
	finishRound(t, fix, st, ctx, "api", 1)

	closedView, err := cl.GetBinding(ctx, "zen", "api")
	if err != nil {
		t.Fatalf("GetBinding: %v", err)
	}
	if closedView.RoundState != remote.RoundClosed || closedView.ClosedRound != 1 {
		t.Fatalf("closedView = %+v, want state closed at round 1", closedView)
	}

	report, err := readRoundFile(t, cl, ctx, "report")
	if err != nil {
		t.Fatalf("RoundFile: %v", err)
	}
	if !strings.Contains(string(report), "status: done") {
		t.Fatalf("reportData = %q, want status: done", string(report))
	}

	if err := absorbRoundBundle(t, ctx, cl, fix, clientDir, headSHA); err != nil {
		t.Fatalf("RoundBundle: %v", err)
	}

	waiting, err := cl.Unconfirmed(ctx, "zen")
	if err != nil || len(waiting) != 1 || waiting[0].Name != "api" || waiting[0].Round != 1 {
		t.Fatalf("Unconfirmed = %+v, %v, want round 1 of api", waiting, err)
	}
	m, err := cl.RoundManifest(ctx, "zen", waiting[0].Binding, 1)
	if err != nil {
		t.Fatalf("RoundManifest: %v", err)
	}
	want := m.Files[slices.IndexFunc(m.Files, func(f remote.ManifestFile) bool { return f.Name == "001-report.md" })]
	body, err := cl.RoundContent(ctx, "zen", waiting[0].Binding, 1, want.Hash, 3)
	if err != nil {
		t.Fatalf("RoundContent: %v", err)
	}
	defer func() { _ = body.Close() }()
	if rest, err := io.ReadAll(body); err != nil || string(rest) != string(report[3:]) {
		t.Fatalf("RoundContent from 3 = %q, %v, want the report's rest", rest, err)
	}
	if err := cl.ConfirmRound(ctx, "zen", waiting[0].Binding, 1, remote.ConfirmRequest{Manifest: m.Hash(), HeldBy: []string{"laptop"}, Machines: 1}); err != nil {
		t.Fatalf("ConfirmRound: %v", err)
	}
	if waiting, err = cl.Unconfirmed(ctx, "zen"); err != nil || len(waiting) != 0 {
		t.Fatalf("Unconfirmed after the confirmation = %+v, %v, want none", waiting, err)
	}
}

// TestReaderArtifactsRoundTrip pins the reader transport: the listing decodes,
// a nested rel downloads byte-for-byte, and an unlisted rel surfaces the
// server's 404 as *client.HTTPError.
func TestReaderArtifactsRoundTrip(t *testing.T) {
	cl, fix := startTestServer(t)
	ctx := context.Background()
	clientDir, headSHA, repoID := initClientRepo(t, fix.gitClient)

	if _, err := cl.CreateBinding(ctx, "zen", remote.CreateBindingRequest{Name: "review", RepoID: repoID, BaseCommit: headSHA}); err != nil {
		t.Fatalf("CreateBinding: %v", err)
	}
	view, err := startRemoteRound(t, ctx, cl, fix, clientDir, headSHA, "review", roundSettings(t, "reviewer", "reviewer"))
	if err != nil {
		t.Fatalf("StartRound: %v", err)
	}
	if view.Shape != store.ShapeReader {
		t.Fatalf("Shape = %q, want %q", view.Shape, store.ShapeReader)
	}

	st, b := serverBinding(t, fix, "review")
	dir := st.ArtifactDir("review", 1, "reviewer")
	if err := os.MkdirAll(filepath.Join(dir, "site"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "site", "index.html"), []byte("<html>hi</html>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.OutputPath("review", 1, "reviewer", "findings"), []byte("the findings\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	b.Serve.ClosedRound, b.Round = 1, 2
	if err := st.Save(b); err != nil {
		t.Fatal(err)
	}

	list, err := cl.RoundArtifacts(ctx, "zen", "review", 1)
	if err != nil {
		t.Fatalf("RoundArtifacts: %v", err)
	}
	if list.Actor != "reviewer" || list.Output != "findings.md" {
		t.Fatalf("list = %+v, want actor reviewer and output findings.md", list)
	}
	var rels []string
	for _, f := range list.Files {
		rels = append(rels, f.Rel)
	}
	if !slices.Equal(rels, []string{"findings.md", "site/index.html"}) {
		t.Fatalf("rels = %v, want the output first then the nested rel", rels)
	}

	rc, err := cl.RoundArtifact(ctx, "zen", "review", 1, "site/index.html")
	if err != nil {
		t.Fatalf("RoundArtifact: %v", err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read artifact: %v", err)
	}
	if string(got) != "<html>hi</html>\n" {
		t.Fatalf("nested artifact = %q", got)
	}

	_, err = cl.RoundArtifact(ctx, "zen", "review", 1, "nope.txt")
	var httpErr *client.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusNotFound {
		t.Fatalf("unlisted rel err = %v, want *HTTPError 404", err)
	}
}

// roundSettings is a round of actor on the test server's one candidate.
func roundSettings(t *testing.T, actor, agent string) []byte {
	t.Helper()
	body, err := json.Marshal(remote.RoundSettings{
		Actor:      actor,
		ActorDef:   roles.Actor{Agent: agent},
		Candidates: []candidate.Candidate{{Name: "haiku", Harness: "claude", Provider: "anthropic", Model: "haiku"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func startRemoteRound(t *testing.T, ctx context.Context, cl *client.Client, fix *testServerFixture, clientDir, headSHA, name string, settings []byte) (remote.BindingView, error) {
	t.Helper()
	runGit(t, clientDir, "branch", "relevo/"+name, headSHA)
	out := "refs/relevo/" + name + "/out"
	if err := fix.gitClient.UpdateRef(ctx, clientDir, out, headSHA, ""); err != nil {
		t.Fatalf("UpdateRef: %v", err)
	}
	snap, err := fix.transport.Snapshot(ctx, clientDir, []string{out}, "")
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	defer func() { _ = snap.Body.Close() }()
	return cl.StartRound(ctx, "zen", name, 1, []byte("# Round 1 Plan\nImplement feature"), settings, snap.Body, "", "", false, nil, false, nil)
}

func commitServerResult(t *testing.T, worktree string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(worktree, "result.txt"), []byte("result\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, worktree, "add", "result.txt")
	runGit(t, worktree, "commit", "-m", "round 1 result")
}

func finishRound(t *testing.T, fix *testServerFixture, st *store.Store, ctx context.Context, name string, round int) {
	t.Helper()
	reportText := "Finished round\n\n```relevo\nstatus: done\n```\n"
	if err := os.WriteFile(st.ReportPath(name, round), []byte(reportText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.DonePath(name, round), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	fix.runner.setAlive(false)
	if err := fix.srv.Tick(ctx); err != nil {
		t.Fatalf("srv.Tick: %v", err)
	}
}

func readRoundFile(t *testing.T, cl *client.Client, ctx context.Context, kind string) ([]byte, error) {
	t.Helper()
	rc, err := cl.RoundFile(ctx, "zen", "api", 1, kind)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(rc)
}

func absorbRoundBundle(t *testing.T, ctx context.Context, cl *client.Client, fix *testServerFixture, clientDir, since string) error {
	t.Helper()
	rc, err := cl.RoundBundle(ctx, "zen", "api", 1, since)
	if err != nil {
		return err
	}
	if rc == nil {
		t.Fatal("RoundBundle returned nil, want a bundle stream")
	}
	defer func() { _ = rc.Close() }()
	absorbed, err := fix.transport.Absorb(ctx, clientDir, remote.ContentTypeGitBundle, rc, []string{"refs/heads/relevo/api"})
	if err != nil {
		return err
	}
	if len(absorbed) == 0 {
		t.Fatal("no refs absorbed")
	}
	return nil
}

func TestAvailableRoundTrip(t *testing.T) {
	var gotPath, gotBody, gotContentType string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotContentType = r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(remote.AvailableResponse{Provider: "anthropic", Removed: 2})
	}))
	defer ts.Close()

	cl := client.New(
		remote.Servers{"zen": remote.ServerEntry{URL: ts.URL, Insecure: true}},
		generateKey(t),
		time.Now,
	)

	resp, err := cl.Available(context.Background(), "zen", "claude/anthropic/haiku")
	if err != nil {
		t.Fatalf("Available: %v", err)
	}
	if resp.Provider != "anthropic" || resp.Removed != 2 {
		t.Fatalf("Available = %+v, want provider anthropic, removed 2", resp)
	}
	if gotPath != "/v1/available" {
		t.Errorf("path = %q, want /v1/available", gotPath)
	}
	if !strings.Contains(gotBody, `"subject":"claude/anthropic/haiku"`) {
		t.Errorf("body = %q, want it naming the subject", gotBody)
	}
	if gotContentType != "application/json" {
		t.Errorf("content-type = %q, want application/json", gotContentType)
	}
}

// TestStartRoundSendsTagsField pins the tags field's wire shape.
func TestStartRoundSendsTagsField(t *testing.T) {
	ctx := context.Background()

	var mu sync.Mutex
	var gotTags string
	var hadTags bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("server ParseMultipartForm: %v", err)
		}
		mu.Lock()
		gotTags = r.FormValue("tags")
		_, hadTags = r.MultipartForm.Value["tags"]
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"api","round_state":"running"}`))
	}))
	defer ts.Close()

	cl := client.New(
		remote.Servers{"zen": remote.ServerEntry{URL: ts.URL, Insecure: true}},
		generateKey(t),
		time.Now,
	)

	tags := []remote.TagRef{
		{Name: "v0", SHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		{Name: "v1", SHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
	}
	if _, err := cl.StartRound(ctx, "zen", "api", 1, []byte("# Plan"), []byte("{}"), nil, "", "", false, tags, false, nil); err != nil {
		t.Fatalf("StartRound with tags: %v", err)
	}
	want, err := json.Marshal(tags)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got, had := gotTags, hadTags
	mu.Unlock()
	if !had {
		t.Fatal("no tags field on the request when tags were given")
	}
	if got != string(want) {
		t.Fatalf("tags field = %q, want %q", got, string(want))
	}

	if _, err := cl.StartRound(ctx, "zen", "api", 1, []byte("# Plan"), []byte("{}"), nil, "", "", false, nil, false, nil); err != nil {
		t.Fatalf("StartRound without tags: %v", err)
	}
	mu.Lock()
	_, had = gotTags, hadTags
	mu.Unlock()
	if had {
		t.Fatal("tags field sent when tags were nil")
	}
}

// TestStartRoundSendsForceField pins the force field's wire shape: written as
// "1" only when force is true, omitted otherwise.
func TestStartRoundSendsForceField(t *testing.T) {
	ctx := context.Background()

	var mu sync.Mutex
	var gotForce string
	var hadForce bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("server ParseMultipartForm: %v", err)
		}
		mu.Lock()
		gotForce = r.FormValue("force")
		_, hadForce = r.MultipartForm.Value["force"]
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"api","round_state":"running"}`))
	}))
	defer ts.Close()

	cl := client.New(
		remote.Servers{"zen": remote.ServerEntry{URL: ts.URL, Insecure: true}},
		generateKey(t),
		time.Now,
	)

	if _, err := cl.StartRound(ctx, "zen", "api", 1, []byte("# Plan"), []byte("{}"), nil, "", "", true, nil, false, nil); err != nil {
		t.Fatalf("StartRound with force: %v", err)
	}
	mu.Lock()
	got, had := gotForce, hadForce
	mu.Unlock()
	if !had {
		t.Fatal("no force field on the request when force was true")
	}
	if got != "1" {
		t.Fatalf("force field = %q, want 1", got)
	}

	if _, err := cl.StartRound(ctx, "zen", "api", 1, []byte("# Plan"), []byte("{}"), nil, "", "", false, nil, false, nil); err != nil {
		t.Fatalf("StartRound without force: %v", err)
	}
	mu.Lock()
	_, had = gotForce, hadForce
	mu.Unlock()
	if had {
		t.Fatal("force field sent when force was false")
	}
}

func TestUnbindRequestsForceOnlyWhenAsked(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var uris []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uris = append(uris, r.URL.RequestURI())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	cl := client.New(
		remote.Servers{"zen": remote.ServerEntry{URL: ts.URL, Insecure: true}},
		generateKey(t),
		time.Now,
	)
	ctx := context.Background()
	if _, err := cl.Unbind(ctx, "zen", "api", true); err != nil {
		t.Fatalf("Unbind force: %v", err)
	}
	if _, err := cl.Unbind(ctx, "zen", "api", false); err != nil {
		t.Fatalf("Unbind: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"/v1/bindings/api/unbind?force=1", "/v1/bindings/api/unbind"}
	if !slices.Equal(uris, want) {
		t.Errorf("requests = %v, want %v", uris, want)
	}
}

func TestUnbindDecodesKeptWorktree(t *testing.T) {
	t.Parallel()

	newClient := func(body string) *client.Client {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(ts.Close)
		return client.New(
			remote.Servers{"zen": remote.ServerEntry{URL: ts.URL, Insecure: true}},
			generateKey(t),
			time.Now,
		)
	}

	cl := newClient(`{"worktree_kept":"/w/api","kept_reason":"uncommitted changes"}`)
	got, err := cl.Unbind(context.Background(), "zen", "api", true)
	if err != nil {
		t.Fatalf("Unbind kept: %v", err)
	}
	if got.WorktreeKept != "/w/api" || got.KeptReason != "uncommitted changes" {
		t.Errorf("Unbind kept = %+v, want the kept fields", got)
	}

	old := newClient(`{}`)
	zero, err := old.Unbind(context.Background(), "zen", "api", true)
	if err != nil {
		t.Fatalf("Unbind empty: %v", err)
	}
	if zero != (remote.UnbindResponse{}) {
		t.Errorf("Unbind empty = %+v, want zero", zero)
	}
}
