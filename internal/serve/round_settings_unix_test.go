//go:build unix

package serve

import (
	"net/http"
	"os"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/roles"
)

// The old settings are a pipe, so the reader stays in the middle of its read
// until the new ones are stored.
func TestASlowReaderDoesNotBringOldSettingsBack(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := startSent(t, env, "api", testSettings())
	requireStatus(t, resp, body, http.StatusCreated)
	st, b := env.runtime(t).Store, loadServed(t, env, "api")
	limits := ServerLimits{MaxTier: harness.TierEdit}

	path := settingsPath(st, "api", 1)
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	env.srv.settings.drop(st.Dir("api"))

	type answer struct {
		settings *remote.RoundSettings
		err      error
	}
	read := make(chan answer, 1)
	go func() {
		s, err := env.srv.loadSettings(st, b, limits)
		read <- answer{s, err}
	}()
	// Opening the pipe waits for the reader to have opened it.
	pipe, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	sent := testSettings(func(s *remote.RoundSettings) {
		s.Actor, s.ActorDef = "thinker", roles.Actor{Agent: "architect"}
	})
	if err := env.srv.storeSettings(st, "api", 1, sent); err != nil {
		t.Fatal(err)
	}
	if _, err := pipe.Write(old); err != nil {
		t.Fatal(err)
	}
	if err := pipe.Close(); err != nil {
		t.Fatal(err)
	}
	if got := <-read; got.err != nil || got.settings == nil || got.settings.Actor != "builder" {
		t.Fatalf("the slow reader got %+v, %v, want the old settings", got.settings, got.err)
	}

	s, err := env.srv.loadSettings(st, b, limits)
	if err != nil || s == nil || s.Actor != "thinker" {
		t.Errorf("after new settings were stored the round runs with %+v, %v", s, err)
	}
}
