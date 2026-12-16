package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/keys"
)

// A secret value is stored where the CLI can reach it, so the surfaces that
// print the config are exactly where it would leak. These tests pin each of
// them with a generated key: the value is written through the real `secret set` path
// and every command a person would run in this situation is checked for it.
//
// No test here reaches a network or spawns anything: they are the in-process
// `run` entry point with a temporary home.

// seedSecret sets a value through the CLI, so the revision the write records is
// the one a real machine would hold rather than one a test wrote directly.
func seedSecret(t *testing.T, name, value string) {
	t.Helper()
	orig := os.Stdin
	os.Stdin = stdinFile(t, value)
	defer func() { os.Stdin = orig }()
	if _, stderr, err := captureOutput(t, func() error {
		return run([]string{"config", "secret", "set", name})
	}); err != nil {
		t.Fatalf("config secret set %s: %v (stderr: %s)", name, err, stderr)
	}
}

// cliSecret is the value `config secret set client.key` takes, and the one line
// of it no surface may print. The CLI validates a client key, so the stored
// value has to be a real key rather than a made-up string, and the line is the
// key's own secret: a surface that leaked the value would print it.
func cliSecret(t *testing.T) (value, leak string) {
	t.Helper()
	kp, err := keys.Generate()
	if err != nil {
		t.Fatalf("keys.Generate: %v", err)
	}
	pem, err := keys.MarshalPrivate(kp)
	if err != nil {
		t.Fatalf("keys.MarshalPrivate: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(pem)), "\n")
	return string(pem), lines[len(lines)/2]
}

// seedConfigAndSecret leaves a machine with a candidate and a secret, which is
// the smallest state in which every surface below answers rather than refusing
// for want of configuration. It returns the line of the stored secret no surface
// may print.
func seedConfigAndSecret(t *testing.T) string {
	t.Helper()
	if _, stderr, err := captureOutput(t, func() error {
		return run([]string{"config", "set", "candidates", secretFixtureCandidates})
	}); err != nil {
		t.Fatalf("config set candidates: %v (stderr: %s)", err, stderr)
	}
	value, leak := cliSecret(t)
	seedSecret(t, config.SecretClientKey, value)
	return leak
}

// secretFixtureCandidates is one candidate, so `config get candidates` has
// something to print.
const secretFixtureCandidates = `[{"name":"m","harness":"claude","provider":"anthropic","model":"sonnet","roles":["builder"]}]`

// surface is one command, and whether its exit code means it answered.
type surface struct {
	args []string
	// reportsVerdict marks a command whose non-zero exit is its answer rather
	// than a failure: doctor exits 1 on a machine with something wrong with it,
	// which is exactly the machine a person runs it on.
	reportsVerdict bool
}

// surfacesToCheck is every command a person runs when a machine holds a secret
// and something has to be looked at: the ones that read the config, the ones
// that list what is stored, the ones that report on the machine, and the
// revision log.
func surfacesToCheck() []surface {
	return []surface{
		{args: []string{"config"}},
		{args: []string{"config", "export"}},
		{args: []string{"config", "get", "candidates"}},
		{args: []string{"config", "log"}},
		{args: []string{"config", "log", "--json"}},
		{args: []string{"config", "secret", "list"}},
		{args: []string{"config", "secret", "list", "--json"}},
		{args: []string{"doctor"}, reportsVerdict: true},
		{args: []string{"doctor", "--json"}, reportsVerdict: true},
	}
}

// TestNoSecretValueIsPrinted pins every surface at once: with the canary stored,
// not one of these commands prints it. A surface that did would be a leak into a
// terminal, a log, or a bugreport someone pastes into an issue.
func TestNoSecretValueIsPrinted(t *testing.T) {
	initRoot(t)
	leak := seedConfigAndSecret(t)

	for _, s := range surfacesToCheck() {
		out, stderr, err := captureOutput(t, func() error { return run(s.args) })
		// A surface that exits early prints nothing for the wrong reason, and
		// the check below would pass anyway. So the only surfaces allowed to
		// fail here are the ones whose exit code is their answer.
		if err != nil && !s.reportsVerdict {
			t.Fatalf("relevo %s: %v (stderr: %s)", strings.Join(s.args, " "), err, stderr)
		}
		if len(out)+len(stderr) == 0 {
			t.Errorf("relevo %s printed nothing at all, so the check below proves nothing",
				strings.Join(s.args, " "))
		}
		for stream, text := range map[string][]byte{"stdout": out, "stderr": stderr} {
			if strings.Contains(string(text), leak) {
				t.Errorf("relevo %s printed the secret on %s:\n%s", strings.Join(s.args, " "), stream, text)
			}
		}
	}
}

// TestTheRevisionLogNamesTheSecretAndNotItsValue pins the surface the earlier
// one only covers by accident: a revision is the one place a value could be
// read back long after the write, and the `set` change it records names the
// secret alone.
func TestTheRevisionLogNamesTheSecretAndNotItsValue(t *testing.T) {
	initRoot(t)
	value, leak := cliSecret(t)
	seedSecret(t, config.SecretClientKey, value)

	out, stderr, err := captureOutput(t, func() error { return run([]string{"config", "log", "--json"}) })
	if err != nil {
		t.Fatalf("config log --json: %v (stderr: %s)", err, stderr)
	}
	var list []revisionJSON
	if err := json.Unmarshal(out, &list); err != nil {
		t.Fatalf("log is not JSON: %v\n%s", err, out)
	}
	found := false
	for _, r := range list {
		if !strings.Contains(string(r.Changes), "secret."+config.SecretClientKey) {
			continue
		}
		found = true
		if strings.Contains(string(r.Changes), leak) || strings.Contains(r.Message, leak) {
			t.Fatalf("revision #%d carries the value: %s", r.Rev, r.Changes)
		}
	}
	if !found {
		t.Errorf("no revision names the secret: the write recorded nothing a reader could see\n%s", out)
	}

	// The one-revision view carries the snapshot too, which is the config
	// document; the secret table is not part of it.
	revs, stderr, err := captureOutput(t, func() error { return run([]string{"config", "log"}) })
	if err != nil {
		t.Fatalf("config log: %v (stderr: %s)", err, stderr)
	}
	if strings.Contains(string(revs), leak) {
		t.Errorf("config log printed the value:\n%s", revs)
	}
}
