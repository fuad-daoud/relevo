package relevo

import (
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
)

// TestASwitchNoteIsCleaned pins what the log may quote of a harness: every machine of the
// owner keeps the line, so an account's directory is its name there and a secret is gone,
// whichever way the round goes on.
func TestASwitchNoteIsCleaned(t *testing.T) {
	t.Parallel()

	const dir, key = "/srv/logins/spare", "sk-ant-" + "api03-AbCdEfGhIjKlMnOp"
	for name, line := range map[string]string{
		"a limit":           `{"type":"error","error":{"type":"provider.rate-limit","message":"Error 429: You have reached your weekly limit. WHAT"}}`,
		"an outage":         `{"type":"error","error":{"type":"provider.transport","message":"WHAT 503 Service Unavailable, the provider has no capacity"}}`,
		"a transport error": `{"type":"error","error":{"type":"provider.transport","message":"read ECONNRESET WHAT"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, b := accountRotateSetup(t, newFakeRunner())
			rt = at(rt, 10*time.Minute)
			rt.Accounts = append(rt.Accounts, account.Account{Name: "spare", Harness: account.Claude, Groups: []string{"none"}, ConfigDir: dir})
			b = transportExitOf(t, rt, b, "ses_1", strings.Replace(line, "WHAT", dir+" "+key, 1)+"\n")
			if _, err := reconcile(t, rt, b); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			notes := switches(t, rt)
			if len(notes) != 1 {
				t.Fatalf("switch entries = %+v, want one", notes)
			}
			if note := notes[0].Note; !strings.Contains(note, "<account spare>") || strings.Contains(note, dir) || strings.Contains(note, key) {
				t.Errorf("note = %q, want neither the directory nor the key", note)
			}
		})
	}
}
