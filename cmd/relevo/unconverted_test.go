package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert"
	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/flock"
	"github.com/fuad-daoud/relevo/internal/setup"
	"github.com/fuad-daoud/relevo/internal/store"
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

// conversionLock is the one file that a look at old data leaves.
const conversionLock = ".stores.lock"

// quietLines are what a harness starts by itself.
var quietLines = [][]string{
	{"mastermind", "init", "--hook", "claude"}, {"mastermind", "init", "--hook", "muse"}, {"mastermind", "notice", "--hook", "claude"},
	{"mastermind", "guide", "--json", "--kind", "opencode", "--session", "s"}, {"mastermind", "guide", "--json", "--cwd", "/"},
	{"status", "--line"}, {"status", "--line", "--json"}, {"push"}, {"push", "--ack", "shop", "1", "--json"},
}

// TestEveryCommandConvertsFirst runs the whole command surface on old data that cannot be
// converted. The attempt comes before the verb's own code, so the verbs that serve, spawn
// or reach the network are safe to name here.
func TestEveryCommandConvertsFirst(t *testing.T) {
	starts := countStarts(t)
	root, _ := oldRoot(t)
	// Each attempt takes this lock, and the folder's own time would tell of its file.
	if err := os.WriteFile(filepath.Join(root, conversionLock), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	before := treeOf(t, os.Getenv("HOME"))
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "ses_old")
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "localhost:42139")
	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "the-csrf-token")

	lines := [][]string{{"serve", "--state", t.TempDir()}}
	for _, e := range registry {
		switch e.Name {
		case "help", "version", "convert", "update", "mcp", "push", "mastermind guide":
			continue
		}
		lines = append(lines, strings.Fields(e.Name))
	}
	for _, args := range lines {
		// Asked before run, so that a gate that lets a verb through fails here
		// and does not start a server.
		if _, _, err := captureOutput(t, func() error { _, err := convertFirst(args); return err }); err == nil {
			t.Fatalf("%v was let through", args)
		}
		stdout, _, err := captureOutput(t, func() error { return run(args) })
		ce := requireCLIError(t, err, codeUnmigrated, "")
		if text := ce.message + ce.next; !strings.Contains(text, "relevo convert") || strings.Contains(ce.message, "\n") || len(stdout) > 0 {
			t.Errorf("%v says %q and prints %q, want one sentence with what to do", args, text, stdout)
		}
		recordInternal(args, err)
		if after := treeOf(t, os.Getenv("HOME")); !maps.Equal(before, after) {
			t.Fatalf("%v changed the machine:\nbefore %v\nafter  %v", args, before, after)
		}
	}
	if got := starts(); len(got) != 0 {
		t.Errorf("the refused verbs started %v", got)
	}
}

// TestWhatNeedsNoDataConvertsNothing has the lines that answer without the stores, and
// those that are no command.
func TestWhatNeedsNoDataConvertsNothing(t *testing.T) {
	_, same := oldRoot(t)
	for _, line := range []string{"help", "--help", "-h", "version", "--version", "-v", "status -h", "bind --help", "serve -h", "nonsense", "statusline"} {
		_, _, err := captureOutput(t, func() error { return run(strings.Fields(line)) })
		var ce *cliError
		if err != nil && !errors.Is(err, errHelpShown) && (!errors.As(err, &ce) || ce.code != codeUsage) {
			t.Errorf("%s = %v, want an answer", line, err)
		}
		same(line)
	}
	if !answersWithoutData([]string{"update", "--to", "v0.27.3"}) {
		t.Error("the older version cannot be installed again without a conversion")
	}
}

// TestWhatAHarnessStartsStaysQuiet covers the callers whose output or exit code ends up in
// a session: a refusal would block its start or its prompts.
func TestWhatAHarnessStartsStaysQuiet(t *testing.T) {
	starts := countStarts(t)
	root, same := oldRoot(t)
	t.Setenv("CLAUDE_ENV_FILE", "")
	_, _, _ = captureOutput(t, func() error { setup.FlushHint(); return nil }) // another test's
	quiet := func(converting bool) {
		for _, args := range quietLines {
			payload := `{"hook_event_name":"UserPromptSubmit","session_id":"s1","cwd":"` + t.TempDir() + `"}`
			code := -1
			orig := os.Stdin
			os.Stdin = stdinFile(t, payload)
			stdout, stderr, _ := captureOutput(t, func() error { code = runCommand(args); return nil })
			os.Stdin = orig
			want, wantCode := "", 0
			if args[0] == "push" {
				wantCode = 1 // nothing was confirmed
			}
			if converting && strings.Join(args, " ") == "status --line" {
				want = "relevo is converting its data\n"
			}
			if string(stdout) != want || len(stderr) > 0 || code != wantCode {
				t.Errorf("%v (converting %v): %q, %q, exit %d, want %q and %d", args, converting, stdout, stderr, code, want, wantCode)
			}
			hookWorkers.Wait()
			if !converting {
				same(strings.Join(args, " "))
			}
		}
	}
	quiet(false)
	release, err := flock.Acquire(context.Background(), filepath.Join(root, conversionLock), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	quiet(true)
	release()
	if got := starts(); len(got) != 0 {
		t.Errorf("they started %v", got)
	}
}

func TestACommandConvertsAndGoesOn(t *testing.T) {
	root, same := oldData(t, oldfixture.Zen(t))
	stdout, stderr, err := captureOutput(t, func() error { return run([]string{"history", "--json"}) })
	if err != nil || !json.Valid(stdout) || len(stderr) > 0 {
		t.Errorf("history --json = %q, %q, %v", stdout, stderr, err)
	}
	same()
	if err := os.Rename(db.StoresDir(root), filepath.Join(root, ".stores.aside-20261201T000000.000Z")); err != nil {
		t.Fatal(err)
	}
	aside := filepath.Join(root, ".stores.aside-20261201T000000.000Z")
	pool, err := db.OpenRaw(db.SharedPath(aside))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(`UPDATE round SET started_at = '2026-12-01T00:00:00.000Z' WHERE binding_id = 'rec-api' AND number = 2`); err != nil {
		t.Fatal(err)
	}
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err = captureOutput(t, func() error { return run([]string{"status", "--all"}) })
	if err != nil || strings.Contains(string(stdout), "converted") {
		t.Errorf("status = %q, %v", stdout, err)
	}
	for _, want := range []string{"comparing with the old data", "converted 9 bindings", convert.ReportPath(root), "1 rounds are only in stores that were set aside"} {
		if !strings.Contains(string(stderr), want) {
			t.Errorf("stderr does not say %q:\n%s", want, stderr)
		}
	}
	same()
}

// TestTheOlderVersionAsksBeforeItBecomesThisOne covers the questions v0.27.3's update and
// its daemon ask the new binary before they put it in their place.
func TestTheOlderVersionAsksBeforeItBecomesThisOne(t *testing.T) {
	root, same := oldData(t, oldfixture.Zen(t))
	stdout, stderr, err := captureOutput(t, func() error { return run([]string{"daemon", "--preflight"}) })
	if err != nil || len(stderr) > 0 || !strings.HasPrefix(string(stdout), "ok ") {
		t.Errorf("preflight = %q, %q, %v", stdout, stderr, err)
	}
	// The daemon of v0.27.3 looks for the first word, and one of this version for the second.
	for _, word := range []string{"split=1", "stores=1"} {
		if !slices.Contains(strings.Fields(string(stdout)), word) {
			t.Errorf("preflight = %q, without %s", stdout, word)
		}
	}
	same()
	if made := built(t, root); len(made) != 0 {
		t.Errorf("it left %v", made)
	}

	var exit exitCodeErr
	if _, _, err := captureOutput(t, func() error { return run([]string{"daemon", "--check"}) }); !errors.As(err, &exit) || exit.code != 1 {
		t.Errorf("check without a daemon = %v", err)
	}
	if stdout, _, err := captureOutput(t, func() error { return run([]string{"daemon", "stop"}) }); err != nil || string(stdout) != "no daemon is running\n" {
		t.Errorf("stop without a daemon = %q, %v", stdout, err)
	}
	lock, err := store.New(root).AcquireDaemonLock()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if stdout, stderr, err := captureOutput(t, func() error { return run([]string{"daemon", "--check"}) }); err != nil || len(stdout)+len(stderr) > 0 {
		t.Errorf("check with one = %q, %q, %v", stdout, stderr, err)
	}
	_, _, err = captureOutput(t, func() error { return run([]string{"daemon", "stop"}) })
	_ = requireCLIError(t, err, codeUnmigrated, "relevo convert")
}

func TestThePreflightSaysWhatIsInTheWay(t *testing.T) {
	_, same := oldRoot(t)
	stdout, stderr, err := captureOutput(t, func() error { return run([]string{"daemon", "--preflight"}) })
	var exit exitCodeErr
	if !errors.As(err, &exit) || exit.code != 1 || len(stdout) > 0 || !strings.Contains(string(stderr), "installation.json") || strings.Contains(string(stderr), "by hand") {
		t.Errorf("preflight = %q, %q, %v", stdout, stderr, err)
	}
	same("the preflight")
}

// TestThePreflightNamesNoCommandThatIsNotThere has what only relevo convert gets past. The
// older version shows the first line of the answer, and has no such command itself.
func TestThePreflightNamesNoCommandThatIsNotThere(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "elsewhere")
	for name, tc := range map[string]struct {
		more  []oldfixture.Row
		local []oldfixture.Row
		harm  func(root string) error
		says  string
	}{
		"a change that was not exchanged": {
			local: []oldfixture.Row{{Table: "shared_pending", Values: map[string]any{"origin": oldfixture.Other, "seq": 1, "entry": "{}", "parked_at": "2026-01-01T00:00:00Z"}}},
			says:  "relevo convert --leave-unsent"},
		"a server with a state directory of its own": {
			local: []oldfixture.Row{{Table: "kv", Values: map[string]any{"key": "serve.daemon", "value_json": `{"root":"` + filepath.Join(stateDir, "serve") + `"}`, "updated_at": "2026-01-01T00:00:00Z"}}},
			says:  "relevo convert --state " + stateDir},
		"clients whose files are not there": {
			harm: func(root string) error { return os.RemoveAll(filepath.Join(root, "serve")) },
			says: "relevo convert --state"},
		"a conversion that failed": {
			harm: func(root string) error {
				return os.Mkdir(filepath.Join(root, ".stores.failed-20261201T000000.000Z"), 0o700)
			},
			says: "run relevo convert to try again"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := oldfixture.Zen(t)
			spec.Shared, spec.Local = append(spec.Shared, tc.more...), append(spec.Local, tc.local...)
			root, _ := oldData(t, spec)
			if tc.harm != nil {
				if err := tc.harm(root); err != nil {
					t.Fatal(err)
				}
			}
			stdout, stderr, err := captureOutput(t, func() error { return run([]string{"daemon", "--preflight"}) })
			var exit exitCodeErr
			if !errors.As(err, &exit) || exit.code != 1 || len(stdout) > 0 {
				t.Errorf("preflight = %q, %v", stdout, err)
			}
			line, rest, _ := strings.Cut(string(stderr), "\n")
			if !strings.Contains(line, tc.says) || !strings.Contains(line, "by hand first") || rest != "" {
				t.Errorf("it says %q", stderr)
			}
			// Typed with this version, the same refusal needs no such advice.
			_, _, err = captureOutput(t, func() error { return run([]string{"status"}) })
			if ce := requireCLIError(t, err, codeUnmigrated, ""); !strings.Contains(ce.message, tc.says) || strings.Contains(ce.message, "by hand") {
				t.Errorf("status says %q", ce.message)
			}
		})
	}
}

// TestThePreflightOfWhatEndsByItselfAdvisesNothingByHand has what is over without this
// version: a round that ends, or room that somebody makes. Whoever put this version in its
// place by hand for that would convert too early.
func TestThePreflightOfWhatEndsByItselfAdvisesNothingByHand(t *testing.T) {
	for name, tc := range map[string]struct {
		more   []oldfixture.Row
		harm   func(root string) error
		says   string
		advice string
	}{
		"a running round": {
			more: oldfixture.Binding{Name: "busy", Machine: oldfixture.Self, Created: oldfixture.Start, RecordID: "rec-busy",
				Events: []oldfixture.Event{{Round: 1, After: time.Minute, Kind: "prompt", Direction: "to_runner"}},
				Record: map[string]any{"record_json": `{"name":"busy","round":1,"state":"active","runner":{"mode":"remote","server":"home"}}`}}.Rows(t),
			says: "still running: busy round 1 on home", advice: "wait until it is over"},
		"too little space": {
			// A file with a hole takes no room itself.
			harm: func(root string) error { return os.Truncate(filepath.Join(root, "api", "003-prompt.md"), 1<<43) },
			says: "converting needs", advice: "make room"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := oldfixture.Zen(t)
			spec.Shared = append(spec.Shared, tc.more...)
			root, _ := oldData(t, spec)
			if tc.harm != nil {
				if err := tc.harm(root); err != nil {
					t.Fatal(err)
				}
			}
			stdout, stderr, err := captureOutput(t, func() error { return run([]string{"daemon", "--preflight"}) })
			var exit exitCodeErr
			if !errors.As(err, &exit) || exit.code != 1 || len(stdout) > 0 {
				t.Errorf("preflight = %q, %v", stdout, err)
			}
			line, rest, _ := strings.Cut(string(stderr), "\n")
			if !strings.Contains(line, tc.says) || !strings.Contains(line, tc.advice) || strings.Contains(line, "by hand") || rest != "" {
				t.Errorf("it says %q", stderr)
			}
		})
	}
}

func TestTheServersStateDirectory(t *testing.T) {
	for line, want := range map[string]string{
		"serve --state /srv": "/srv", "serve --listen :1 --state=/srv": "/srv", "serve gc -state /srv": "/srv",
		"gate --serve --state /srv": "/srv", "show a --owner b --state /srv": "/srv",
		"serve": "", "serve --state": "", "status --state /srv": "",
	} {
		if got := stateArg(strings.Fields(line)); got != want {
			t.Errorf("%s: %q, want %q", line, got, want)
		}
	}
}

func TestTheDaemonSaysThatAnOlderVersionRan(t *testing.T) {
	root, _ := oldData(t, oldfixture.Zen(t))
	if _, _, err := captureOutput(t, func() error { return run([]string{"convert", "--json"}) }); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(was)
	warnOldVersionRan(root)
	if log.Len() > 0 {
		t.Errorf("nobody ran one, and it says %s", &log)
	}
	if err := os.WriteFile(filepath.Join(root, "relevo.db-wal"), []byte("more"), 0o600); err != nil {
		t.Fatal(err)
	}
	warnOldVersionRan(root)
	if !strings.Contains(log.String(), "relevo.db-wal was written") || !strings.Contains(log.String(), "--set-aside") {
		t.Errorf("it says %s", &log)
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
