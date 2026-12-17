package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestAServerThatKeepsNothingIsNotAnError pins the answer of a server that does not know
// the question.
func TestAServerThatKeepsNothingIsNotAnError(t *testing.T) {
	status := http.StatusNotFound
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"error":"not_found"}`)
	}))
	defer ts.Close()
	cl := testClient(t, ts)
	if got, err := cl.Unconfirmed(context.Background(), "zen"); err != nil || got != nil {
		t.Errorf("Unconfirmed = %+v, %v, want none", got, err)
	}
	status = http.StatusForbidden
	if _, err := cl.Unconfirmed(context.Background(), "zen"); err == nil {
		t.Error("a refusal reads as a server that keeps nothing")
	}
}

// TestADownloadMayTakeLongButNotStandStill pins the two sides of the deadline: a slow
// file arrives whole, and one whose bytes stop coming ends in an error that says so.
func TestADownloadMayTakeLongButNotStandStill(t *testing.T) {
	old := roundFileDeadline
	roundFileDeadline = 300 * time.Millisecond
	t.Cleanup(func() { roundFileDeadline = old })

	const parts = 8
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from, _ := strconv.Atoi(r.URL.Query().Get("from"))
		for i := from; i < parts; i++ {
			_, _ = io.WriteString(w, "x")
			w.(http.Flusher).Flush()
			wait := 60 * time.Millisecond
			if strings.HasSuffix(r.URL.Path, "/stuck") && i == 1 {
				wait = 10 * time.Second
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(wait):
			}
		}
	}))
	defer ts.Close()
	cl := testClient(t, ts)

	read := func(hash string, from int64) (string, error) {
		t.Helper()
		body, err := cl.RoundContent(context.Background(), "zen", "b1", 1, hash, from)
		if err != nil {
			t.Fatalf("RoundContent %s: %v", hash, err)
		}
		defer func() { _ = body.Close() }()
		got, err := io.ReadAll(body)
		return string(got), err
	}
	if got, err := read("slow", 0); err != nil || len(got) != parts {
		t.Errorf("a file that takes longer than the deadline = %q, %v, want all of it", got, err)
	}
	if got, err := read("slow", 5); err != nil || len(got) != parts-5 {
		t.Errorf("a file from 5 on = %q, %v, want the rest", got, err)
	}
	got, err := read("stuck", 0)
	if !errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), "no data for") || got != "xx" {
		t.Errorf("a file that stands still = %q, %v, want ErrUnreachable that says so", got, err)
	}
}
