package client

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/fuad-daoud/relevo/internal/remote"
)

// TestHistoryIsAskedByItsOwnRoutes has a server answer each question for old rounds, and checks
// what it was asked.
func TestHistoryIsAskedByItsOwnRoutes(t *testing.T) {
	var asked []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		asked = append(asked, r.Method+" "+r.URL.RequestURI()+string(body))
		switch r.URL.RequestURI() {
		case "/v1/history?after=":
			_, _ = io.WriteString(w, `{"rounds":[{"binding":"01A","round":2,"closed_at":"2026-10-01T00:00:00Z"}]}`)
		case "/v1/history?after=01A%2F2":
			_, _ = io.WriteString(w, `{"rounds":[]}`)
		case "/v1/history/01A/2/manifest":
			_, _ = io.WriteString(w, `{"binding":"01A","round":2}`)
		case "/v1/history/01A/2/content/ab?from=3":
			_, _ = io.WriteString(w, "rest")
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	defer ts.Close()
	h, ctx := History{Client: testClient(t, ts)}, t.Context()

	if rounds, err := h.Unconfirmed(ctx, "zen"); err != nil || len(rounds) != 1 || rounds[0].Binding != "01A" {
		t.Errorf("Unconfirmed = %+v, %v", rounds, err)
	}
	if m, err := h.RoundManifest(ctx, "zen", "01A", 2); err != nil || m.Binding != "01A" || m.Round != 2 {
		t.Errorf("RoundManifest = %+v, %v", m, err)
	}
	content, err := h.RoundContent(ctx, "zen", "01A", 2, "ab", 3)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(content)
	_ = content.Close() // it was only read
	if err != nil || string(body) != "rest" {
		t.Errorf("RoundContent = %q, %v", body, err)
	}
	if err := h.ConfirmRound(ctx, "zen", "01A", 2, remote.ConfirmRequest{Manifest: "h"}); err != nil {
		t.Errorf("ConfirmRound: %v", err)
	}
	if want := []string{
		"GET /v1/history?after=", "GET /v1/history?after=01A%2F2", "GET /v1/history/01A/2/manifest",
		"GET /v1/history/01A/2/content/ab?from=3", `POST /v1/history/01A/2/held{"manifest":"h"}`,
	}; !slices.Equal(asked, want) {
		t.Errorf("the server was asked %q, want %q", asked, want)
	}
}

// TestAServerThatDoesNotKnowHistoryHasToBeUpgraded pins that it does not read as one with no
// old rounds, which would be left there for good, and that a refusal is told as what it is.
func TestAServerThatDoesNotKnowHistoryHasToBeUpgraded(t *testing.T) {
	status := http.StatusNotFound
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer ts.Close()
	h := History{Client: testClient(t, ts)}
	if _, err := h.Unconfirmed(t.Context(), "zen"); !errors.Is(err, ErrNoHistory) {
		t.Errorf("an older server: %v, want ErrNoHistory", err)
	}
	status = http.StatusForbidden
	if _, err := h.Unconfirmed(t.Context(), "zen"); err == nil || errors.Is(err, ErrNoHistory) {
		t.Errorf("a server that refuses: %v", err)
	}
}
