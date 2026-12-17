package main

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// oldRoot gives the machine a state root an older relevo left: its databases, which
// are no databases here so that any open of one fails loudly, and its other files.
// same fails the test unless every file there, and nothing else, is as it was.
func oldRoot(t *testing.T) (root string, same func(what string)) {
	t.Helper()
	root = verbHome(t)
	for name, body := range map[string]string{
		"relevo.db": "an older relevo's rows", "relevo-local.db": "its secrets",
		"relevo.db-wal": "not yet in the file", "shop/001-prompt.md": "a round",
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The whole home, because a verb could also make something beside the root.
	home := os.Getenv("HOME")
	before := treeOf(t, home)
	return root, func(what string) {
		t.Helper()
		if after := treeOf(t, home); !maps.Equal(before, after) {
			t.Errorf("%s changed the machine:\nbefore %v\nafter  %v", what, before, after)
		}
	}
}

// treeOf is every path under dir with its mode, its change time and its bytes.
func treeOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		out[path] = info.Mode().String() + " " + info.ModTime().String()
		if !e.IsDir() {
			body, err := os.ReadFile(path)
			out[path] += " " + string(body)
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return out
}

// TestEveryCommandStopsAtAnOlderRelevosData runs the whole command surface on a root
// that has yet to be converted. The refusal comes before the verb's own code, so
// the verbs that serve, spawn or reach the network are safe to name here.
func TestEveryCommandStopsAtAnOlderRelevosData(t *testing.T) {
	starts := countStarts(t)
	_, same := oldRoot(t)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "ses_old")
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "localhost:42139")
	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "the-csrf-token")

	lines := [][]string{{"daemon", "--check"}, {"daemon", "--preflight"}, {"daemon", "stop"}, {"serve", "--state", t.TempDir()}}
	for _, e := range registry {
		if e.Name == "help" || e.Name == "version" || e.Name == "convert" {
			continue
		}
		lines = append(lines, strings.Fields(e.Name))
	}
	for _, args := range lines {
		// Asked before run, so that a gate that lets a verb through fails here
		// and does not start a server.
		if err := refuseUnconverted(args); !errors.Is(err, db.ErrConvertFirst) {
			t.Fatalf("%v = %v, want ErrConvertFirst", args, err)
		}
		_, _, err := captureOutput(t, func() error { return run(args) })
		ce := requireCLIError(t, err, codeUnmigrated, "")
		if !strings.Contains(ce.message, "converted first") {
			t.Errorf("%v says %q, want it to say what to do", args, ce.message)
		}
		recordInternal(args, err)
		same(strings.Join(args, " "))
	}
	if got := starts(); len(got) != 0 {
		t.Errorf("the refused verbs started %v", got)
	}
}

// TestTheProgramDescribesItselfWithoutData pins the verbs that need no data.
func TestTheProgramDescribesItselfWithoutData(t *testing.T) {
	_, same := oldRoot(t)
	for _, verb := range []string{"help", "--help", "-h", "version", "--version", "-v"} {
		if _, _, err := captureOutput(t, func() error { return run([]string{verb}) }); err != nil {
			t.Errorf("%s = %v, want an answer", verb, err)
		}
		same(verb)
	}
}

// TestHooksAndTheStatusLineStaySoftOnAnOlderRelevosData covers the two callers that
// act on the exit code. A refusal would block a session's start and its prompts.
func TestHooksAndTheStatusLineStaySoftOnAnOlderRelevosData(t *testing.T) {
	_, same := oldRoot(t)
	t.Setenv("CLAUDE_ENV_FILE", "")
	for event, args := range map[string][]string{
		"SessionStart":     {"mastermind", "init", "--hook", "claude"},
		"UserPromptSubmit": {"mastermind", "notice", "--hook", "claude"},
		"":                 {"status", "--line"},
	} {
		payload := `{"hook_event_name":"` + event + `","session_id":"s1","cwd":"` + t.TempDir() + `"}`
		stdout, stderr, err := runWithStdin(t, payload, args...)
		if err != nil {
			t.Errorf("%v = %v, want exit 0", args, err)
		}
		if !strings.Contains(string(stdout)+string(stderr), "converted first") {
			t.Errorf("%v printed %q and %q, want the reason", args, stdout, stderr)
		}
		hookWorkers.Wait()
		same(strings.Join(args, " "))
	}
}

// TestTheDaemonAndTheServerStopAtAnOlderRelevosData goes past the commands' own
// check, to what the two long-running programs do first: a lock file or a
// temp folder would be the first trace of either.
func TestTheDaemonAndTheServerStopAtAnOlderRelevosData(t *testing.T) {
	_, same := oldRoot(t)
	if h, err := openDaemonHandles(filepath.Join(t.TempDir(), "pprof")); !errors.Is(err, db.ErrConvertFirst) {
		t.Errorf("the daemon = %+v, %v, want ErrConvertFirst", h, err)
	}
	same("the daemon")

	serveFlags, _ := serveFlagSet()
	if st, err := loadServeRunState(serveFlags); !errors.Is(err, db.ErrConvertFirst) {
		t.Errorf("the server = %+v, %v, want ErrConvertFirst", st, err)
	}
	same("the server")

	if _, err := newRuntime(); !errors.Is(err, db.ErrConvertFirst) {
		t.Errorf("a verb's runtime = %v, want ErrConvertFirst", err)
	}
	same("a verb's runtime")
}
