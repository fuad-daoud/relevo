// This file is package client, not client_test: it replaces the unexported retry
// backoff and download deadline, which an external test cannot reach.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/remote"
)

func testClient(t *testing.T, ts *httptest.Server) *Client {
	t.Helper()
	kp, err := keys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return New(remote.Servers{"zen": remote.ServerEntry{URL: ts.URL, Insecure: true}}, kp, time.Now)
}

// injectSleep replaces the package's backoff sleep for one test and reports
// what was asked for.
func injectSleep(t *testing.T) func() []time.Duration {
	t.Helper()
	var mu sync.Mutex
	var slept []time.Duration
	orig := sleep
	sleep = func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		slept = append(slept, d)
		return nil
	}
	t.Cleanup(func() { sleep = orig })
	return func() []time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Duration(nil), slept...)
	}
}

type retryCase struct {
	name         string
	status       int
	succeedAfter int // answer 200 from this attempt on; 0 never succeeds
	call         func(*Client, context.Context) error
	wantAttempts int
	wantSleeps   []time.Duration
	wantErr      error
	wantInErr    []string
	wantNoHTML   bool
}

// retryPolicyCases pins each covered call's retry behaviour; wantSleeps is exact.
func retryPolicyCases() []retryCase {
	whoAmI := func(cl *Client, ctx context.Context) error {
		_, err := cl.WhoAmI(ctx, "zen")
		return err
	}
	getBinding := func(cl *Client, ctx context.Context) error {
		_, err := cl.GetBinding(ctx, "zen", "api")
		return err
	}
	return []retryCase{
		{
			name:         "a gateway body is an unreachable, never the CDN HTML",
			status:       http.StatusBadGateway,
			call:         whoAmI,
			wantAttempts: retryAttempts,
			wantSleeps:   []time.Duration{time.Second, 2 * time.Second, 4 * time.Second},
			wantErr:      ErrUnreachable,
			wantInErr:    []string{"502"},
			wantNoHTML:   true,
		},
		{
			name:         "a later attempt that succeeds ends the retry",
			status:       http.StatusServiceUnavailable,
			succeedAfter: 2,
			call:         getBinding,
			wantAttempts: 3,
			wantSleeps:   []time.Duration{time.Second, 2 * time.Second},
		},
		{
			name:         "attempts are exhausted at retryAttempts",
			status:       http.StatusBadGateway,
			call:         whoAmI,
			wantAttempts: retryAttempts,
			wantSleeps:   []time.Duration{time.Second, 2 * time.Second, 4 * time.Second},
			wantErr:      ErrUnreachable,
		},
		{
			name:         "Done is not idempotent and is never retried",
			status:       http.StatusBadGateway,
			call:         func(cl *Client, ctx context.Context) error { _, err := cl.Done(ctx, "zen", "api"); return err },
			wantAttempts: 1,
			wantErr:      ErrUnreachable,
		},
		{
			name:   "StartRound without the idempotent flag is one attempt",
			status: http.StatusBadGateway,
			call: func(cl *Client, ctx context.Context) error {
				_, err := cl.StartRound(ctx, "zen", "api", 1, []byte("# Plan"), []byte("{}"), nil, "", "", false, nil, false, nil)
				return err
			},
			wantAttempts: 1,
			wantErr:      ErrUnreachable,
		},
	}
}

func TestRetryPolicy(t *testing.T) {
	for _, tc := range retryPolicyCases() {
		t.Run(tc.name, func(t *testing.T) {
			handler, attempts := flakyGateway(tc)
			ts := httptest.NewServer(handler)
			defer ts.Close()
			cl := testClient(t, ts)
			slept := injectSleep(t)

			err := tc.call(cl, context.Background())
			checkRetryOutcome(t, tc, err, attempts(), slept())
		})
	}
}

func flakyGateway(tc retryCase) (http.HandlerFunc, func() int) {
	var mu sync.Mutex
	attempts := 0
	handler := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		n := attempts
		mu.Unlock()
		if tc.succeedAfter > 0 && n > tc.succeedAfter {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"api","round_state":"idle"}`))
			return
		}
		w.WriteHeader(tc.status)
		_, _ = w.Write([]byte("<html>" + strconv.Itoa(tc.status) + "</html>"))
	}
	return handler, func() int {
		mu.Lock()
		defer mu.Unlock()
		return attempts
	}
}

func checkRetryOutcome(t *testing.T, tc retryCase, err error, attempts int, sleeps []time.Duration) {
	t.Helper()
	if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
		t.Fatalf("err = %v, want it to wrap %v", err, tc.wantErr)
	}
	if tc.wantErr == nil && err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if tc.wantNoHTML && strings.Contains(err.Error(), "<html") {
		t.Fatalf("err = %q, want no HTML body in the error text", err)
	}
	for _, want := range tc.wantInErr {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, want it to contain %q", err, want)
		}
	}
	if attempts != tc.wantAttempts {
		t.Fatalf("attempts = %d, want %d", attempts, tc.wantAttempts)
	}
	if !slices.Equal(sleeps, tc.wantSleeps) {
		t.Fatalf("sleeps = %v, want %v", sleeps, tc.wantSleeps)
	}
}

// TestStartRoundRetryReReadsTheSpooledBody pins a retried StartRound: the
// second request carries the first's plan and bundle bytes.
//
// Mutation: drop startRoundAttempt's Seek(0, SeekStart) and they come out empty.
func TestStartRoundRetryReReadsTheSpooledBody(t *testing.T) {
	type seen struct{ plan, bundle string }
	var mu sync.Mutex
	var reqs []seen
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plan := r.FormValue("plan")
		bundle := ""
		if f, _, err := r.FormFile("bundle"); err == nil {
			b, _ := io.ReadAll(f)
			bundle = string(b)
			_ = f.Close()
		}
		mu.Lock()
		reqs = append(reqs, seen{plan: plan, bundle: bundle})
		n := len(reqs)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html>502</html>"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"api","round_state":"running"}`))
	}))
	defer ts.Close()
	cl := testClient(t, ts)
	injectSleep(t)

	plan := []byte("# Round 1 plan\n")
	bundle := []byte("bundle-bytes-0123456789")
	view, err := cl.StartRound(context.Background(), "zen", "api", 1, plan, []byte("{}"), bytes.NewReader(bundle), "", "", false, nil, true, nil)
	if err != nil {
		t.Fatalf("StartRound: %v", err)
	}
	if view.Name != "api" {
		t.Fatalf("view.Name = %q, want api", view.Name)
	}

	mu.Lock()
	got := append([]seen(nil), reqs...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("requests = %d, want 2 (one 502, one retry)", len(got))
	}
	if got[1].plan != string(plan) {
		t.Fatalf("retry plan = %q, want %q", got[1].plan, string(plan))
	}
	if got[1].bundle != string(bundle) {
		t.Fatalf("retry bundle = %q, want %q", got[1].bundle, string(bundle))
	}
}

// TestStartRoundCarriesVerifyField pins the round form's verify field: a
// non-nil verify spools "verify=0"/"1"; nil omits it, leaving the server's own
// policy in charge.
func TestStartRoundCarriesVerifyField(t *testing.T) {
	parse := func(t *testing.T, verify *bool) map[string][]string {
		t.Helper()
		tmp, _, _, ct, err := spoolStartRound(1, []byte("# Plan"), []byte(`{"actor":"builder"}`), nil, "", "", false, nil, verify)
		if err != nil {
			t.Fatalf("spoolStartRound: %v", err)
		}
		defer func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }()
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			t.Fatalf("seek: %v", err)
		}
		mr := multipart.NewReader(tmp, strings.Split(ct, "boundary=")[1])
		form, err := mr.ReadForm(1 << 20)
		if err != nil {
			t.Fatalf("ReadForm: %v", err)
		}
		return form.Value
	}

	no := false
	if got := parse(t, &no)["verify"]; len(got) != 1 || got[0] != "0" {
		t.Fatalf("verify=0 spooled %v, want [0]", got)
	}
	yes := true
	if got := parse(t, &yes)["verify"]; len(got) != 1 || got[0] != "1" {
		t.Fatalf("verify=1 spooled %v, want [1]", got)
	}
	if got := parse(t, nil)["settings"]; len(got) != 1 || got[0] != `{"actor":"builder"}` {
		t.Fatalf("settings spooled %v, want them as given", got)
	}
	if got, ok := parse(t, nil)["verify"]; ok {
		t.Fatalf("nil verify did not omit the field: %v", got)
	}
}

func TestClientVersionHeader(t *testing.T) {
	var mu sync.Mutex
	var heads []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		heads = append(heads, r.Header.Get(remote.HeaderClientVersion))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"api"}`))
	}))
	defer ts.Close()
	cl := testClient(t, ts)

	old := Version
	Version = "v9.9.9-test"
	t.Cleanup(func() { Version = old })

	ctx := context.Background()
	if _, err := cl.WhoAmI(ctx, "zen"); err != nil {
		t.Fatalf("WhoAmI: %v", err)
	}
	if _, err := cl.GetBinding(ctx, "zen", "api"); err != nil {
		t.Fatalf("GetBinding: %v", err)
	}
	if _, err := cl.RoundManifest(ctx, "zen", "api", 1); err != nil {
		t.Fatalf("RoundManifest: %v", err)
	}

	mu.Lock()
	got := append([]string(nil), heads...)
	mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("requests = %d, want 3", len(got))
	}
	for i, h := range got {
		if h != "v9.9.9-test" {
			t.Fatalf("request %d header %s = %q, want the client's version on every request", i, remote.HeaderClientVersion, h)
		}
	}
}

// TestRoundFileDeadline pins RoundFile's per-attempt deadline: a server slower
// than the test-shortened deadline is cut short with a retryable ErrUnreachable.
//
// Mutation: drop the WithTimeout from RoundFile and the call succeeds.
func TestRoundFileDeadline(t *testing.T) {
	const slowServerFallback = 10 * time.Second

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return // client gave up: no reply
		case <-time.After(slowServerFallback):
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("report\n"))
	}))
	defer ts.Close()
	cl := testClient(t, ts)
	slept := injectSleep(t)

	old := roundFileDeadline
	roundFileDeadline = 50 * time.Millisecond
	t.Cleanup(func() { roundFileDeadline = old })

	start := time.Now()
	rc, err := cl.RoundFile(context.Background(), "zen", "api", 1, "report")
	elapsed := time.Since(start)
	if rc != nil {
		_ = rc.Close()
	}
	if err == nil {
		t.Fatal("RoundFile against a server slower than the deadline succeeded")
	}
	if !errors.Is(err, ErrUnreachable) {
		t.Fatalf("err = %v, want it to wrap ErrUnreachable", err)
	}
	if got := slept(); len(got) != retryAttempts-1 {
		t.Fatalf("sleeps = %v, want %d backoffs", got, retryAttempts-1)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("RoundFile took %s: the deadline did not cut the call short", elapsed)
	}
}

// TestCheckRedirectRefusesAndDoesNotRetry pins the redirect refusal: the
// client returns ErrRedirect, the redirect target sees nothing, and the signed
// request goes out exactly once -- no retry.
//
// Mutation: drop the CheckRedirect from getHTTPClient and the client follows
// the 307, so the redirect target sees a request.
func TestCheckRedirectRefusesAndDoesNotRetry(t *testing.T) {
	var mu sync.Mutex
	var secondHits int
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		secondHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"label":"laptop"}`))
	}))
	defer second.Close()

	var firstHits int
	first := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		firstHits++
		mu.Unlock()
		http.Redirect(w, r, second.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer first.Close()

	kp, err := keys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	cl := New(remote.Servers{"zen": remote.ServerEntry{URL: first.URL, Insecure: true}}, kp, time.Now)

	_, err = cl.WhoAmI(context.Background(), "zen")
	if !errors.Is(err, ErrRedirect) {
		t.Fatalf("err = %v, want ErrRedirect", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if secondHits != 0 {
		t.Fatalf("redirect target saw %d requests, want 0", secondHits)
	}
	if firstHits != 1 {
		t.Fatalf("first server saw %d requests, want exactly 1 (no retry)", firstHits)
	}
}

// TestResponseErrorMapsAudienceRefusals pins the two 401 mappings: a
// bad_signature with no Relevo-Auth header is an old server, and
// wrong_audience is a request signed for another server. Both are plain
// sentinels; a bad_signature that carries the header stays an *HTTPError.
func TestResponseErrorMapsAudienceRefusals(t *testing.T) {
	tests := []struct {
		name       string
		authHeader string
		code       remote.Code
		wantErr    error
		wantHTTP   bool
	}{
		{
			name:     "old server: bad_signature with no Relevo-Auth",
			code:     remote.CodeBadSignature,
			wantErr:  ErrServerTooOld,
			wantHTTP: false,
		},
		{
			name:       "new server: bad_signature with Relevo-Auth",
			authHeader: remote.AuthSchemeAudience,
			code:       remote.CodeBadSignature,
			wantHTTP:   true,
		},
		{
			name:       "wrong audience",
			authHeader: remote.AuthSchemeAudience,
			code:       remote.CodeWrongAudience,
			wantErr:    ErrWrongAudience,
			wantHTTP:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.authHeader != "" {
					w.Header().Set(remote.HeaderAuthScheme, tc.authHeader)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(remote.ErrorBody{Code: tc.code, Message: string(tc.code)})
			}))
			defer ts.Close()

			cl := testClient(t, ts)
			_, err := cl.WhoAmI(context.Background(), "zen")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			var httpErr *HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("err = %v (%T), want *HTTPError", err, err)
			}
			if httpErr.Body.Code != tc.code {
				t.Fatalf("code = %q, want %q", httpErr.Body.Code, tc.code)
			}
		})
	}
}

func TestRoundFileFrom(t *testing.T) {
	t.Run("headers present", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/bindings/api/rounds/1/files/log" {
				t.Fatalf("unexpected path: %s", r.URL.Path)
			}
			if r.URL.Query().Get("from") != "10" {
				t.Fatalf("unexpected from query: %s", r.URL.Query().Get("from"))
			}
			w.Header().Set(remote.HeaderFileSize, "42")
			w.Header().Set(remote.HeaderFileFrom, "10")
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("remainder"))
		}))
		defer ts.Close()

		cl := testClient(t, ts)
		rc, fr, err := cl.RoundFileFrom(context.Background(), "zen", "api", 1, "log", 10)
		if err != nil {
			t.Fatalf("RoundFileFrom: %v", err)
		}
		defer func() { _ = rc.Close() }()

		if !fr.Honored {
			t.Fatal("fr.Honored = false, want true")
		}
		if fr.From != 10 {
			t.Fatalf("fr.From = %d, want 10", fr.From)
		}
		if fr.Size != 42 {
			t.Fatalf("fr.Size = %d, want 42", fr.Size)
		}
		body, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if string(body) != "remainder" {
			t.Fatalf("body = %q, want remainder", string(body))
		}
	})

	t.Run("headers absent", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("whole file"))
		}))
		defer ts.Close()

		cl := testClient(t, ts)
		rc, fr, err := cl.RoundFileFrom(context.Background(), "zen", "api", 1, "log", 10)
		if err != nil {
			t.Fatalf("RoundFileFrom: %v", err)
		}
		defer func() { _ = rc.Close() }()

		if fr.Honored {
			t.Fatal("fr.Honored = true, want false")
		}
		body, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if string(body) != "whole file" {
			t.Fatalf("body = %q, want whole file", string(body))
		}
	})
}

func TestTransportBoundsDialAndHandshake(t *testing.T) {
	origDial, origTimeout := dialer, dialTimeout
	t.Cleanup(func() { dialer, dialTimeout = origDial, origTimeout })
	dialTimeout = 100 * time.Millisecond
	var mu sync.Mutex
	dials, bounded := 0, true
	dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dials++
		if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > time.Second {
			bounded = false
		}
		mu.Unlock()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	injectSleep(t)
	kp, err := keys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	cl := New(remote.Servers{"zen": remote.ServerEntry{URL: "https://192.0.2.1:9", Insecure: true}}, kp, time.Now)

	start := time.Now()
	_, err = cl.GetBinding(context.Background(), "zen", "api")
	if !errors.Is(err, ErrUnreachable) {
		t.Fatalf("GetBinding err = %v, want ErrUnreachable", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("GetBinding took %v against a dial that never completes", took)
	}
	mu.Lock()
	defer mu.Unlock()
	if dials != retryAttempts || !bounded {
		t.Fatalf("dials = %d (want %d), every dial deadline-bounded = %v", dials, retryAttempts, bounded)
	}
	tr, ok := cl.getHTTPClient(cl.servers["zen"]).Transport.(*http.Transport)
	if !ok || tr.TLSHandshakeTimeout != tlsHandshakeTimeout || tr.ResponseHeaderTimeout != 0 {
		t.Fatalf("transport = %+v, want the handshake bound and no header bound", tr)
	}
}
