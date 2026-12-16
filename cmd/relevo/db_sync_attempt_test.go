package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	relevosync "github.com/fuad-daoud/relevo/internal/sync"
)

// seedAttempt writes the daemon's last-attempt marker beside a tick marker
// that still says the last tick was fine, which is the machine the old status
// read as healthy.
func seedAttempt(t *testing.T, local *db.DB, a relevosync.Attempt) {
	t.Helper()
	body, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("encode the attempt: %v", err)
	}
	if err := local.KVPut(relevosync.KeyLastAttempt, body); err != nil {
		t.Fatalf("write the attempt marker: %v", err)
	}
}

func staleHealthyMachine() dbSyncStatusCase {
	return dbSyncStatusCase{
		name:      "stale times",
		enabled:   true,
		tickOK:    true,
		remote:    syncStatusRemote,
		namespace: syncStatusNamespace,
		token:     syncStatusSecret,
	}
}

func TestStatusShowsAFailedAttemptOnBothShapes(t *testing.T) {
	local := directSyncStatus(t, staleHealthyMachine())
	end := time.Date(2026, 10, 4, 12, 5, 0, 0, time.UTC)
	seedAttempt(t, local, relevosync.Attempt{
		Start: end.Add(-time.Second), End: end, Exported: 3, Applied: 1,
		Error: "remote down\x1b[31m", Attention: true,
	})

	text := syncStatusLine(t, local)
	for _, want := range []string{"last attempt failed at 2026-10-04T12:05:00Z", "remote down", "exported 3, applied 1", "needs attention"} {
		if !strings.Contains(text, want) {
			t.Errorf("status line %q is missing %q", text, want)
		}
	}
	if strings.Contains(text, "\x1b") {
		t.Errorf("status line %q carries a control sequence", text)
	}

	doc := syncStatusJSON(t, local)
	if doc.LastAttempt == nil || doc.LastAttempt.Error == "" || !doc.LastAttempt.Attention ||
		doc.LastAttempt.Exported != 3 || doc.LastAttempt.Applied != 1 {
		t.Errorf("document last_attempt = %+v, want the failed attempt", doc.LastAttempt)
	}

	state, err := relevosync.ReadState(local)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	if got := relevosync.Token(state); got != relevosync.TokenBehind {
		t.Errorf("token for a machine whose last attempt failed = %q, want %q", got, relevosync.TokenBehind)
	}
}

func TestStatusShowsACleanAttemptAndOmitsNone(t *testing.T) {
	local := directSyncStatus(t, staleHealthyMachine())

	text := syncStatusLine(t, local)
	if strings.Contains(text, "last attempt") {
		t.Errorf("a machine with no recorded attempt rendered one: %q", text)
	}

	end := time.Date(2026, 10, 4, 12, 5, 0, 0, time.UTC)
	seedAttempt(t, local, relevosync.Attempt{Start: end.Add(-time.Second), End: end, Exported: 2})
	text = syncStatusLine(t, local)
	if !strings.Contains(text, "last attempt ok at 2026-10-04T12:05:00Z (exported 2, applied 0)") {
		t.Errorf("status line %q does not show the clean attempt", text)
	}
}
