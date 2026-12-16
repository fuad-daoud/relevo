package main

import (
	"errors"
	"io"
	"strings"
	"testing"

	relevosync "github.com/fuad-daoud/relevo/internal/sync"
)

// testVerbTokens are the values the fixture hands every verb. A test that greps
// for one of them is looking for a credential that leaked; they are long and
// unmistakable on purpose.
const (
	testVerbTokenStdin = "FIXTURE-TOKEN-STDIN-aaaaaaaaaaaaaaaaaaaa"
)

// TestEverySyncVerbSaysItWasRemoved walks every verb from the command line. None
// may read a secret first: a person who types a passphrase to be refused has
// typed it for nothing.
func TestEverySyncVerbSaysItWasRemoved(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	prev := dbSyncTokenStdin
	dbSyncTokenStdin = &testReader{err: errors.New("a removed verb read its standard input")}
	t.Cleanup(func() { dbSyncTokenStdin = prev })

	for _, args := range [][]string{
		{"enable", "--token-stdin"}, {"disable"}, {"retry"}, {"status"}, {"push"}, {"pull"},
		{"reconcile"}, {"unlock"}, {"rekey"}, {"invite"},
	} {
		t.Run(args[0], func(t *testing.T) {
			out, _, err := captureOutput(t, func() error { return run(append([]string{"db", "sync"}, args...)) })
			ce := requireCLIError(t, err, codeRefused, "")
			if ce.message != "cloud sync was removed" || len(out) != 0 {
				t.Errorf("db sync %s = %q with stdout %q, want only the removal", args[0], ce.message, out)
			}
		})
	}
}

// TestAMachineWithSyncOnKeepsItsOtherVerbs covers a machine that had cloud sync
// enabled: a takeover, which would need the other machine's log, is refused, and
// a gate is recorded here and reported as done.
func TestAMachineWithSyncOnKeepsItsOtherVerbs(t *testing.T) {
	verbHome(t)
	d, err := openDBDirect(machineDBPath())
	if err != nil {
		t.Fatalf("openDBDirect: %v", err)
	}
	seedSyncStatusLocal(t, d.Local(), dbSyncStatusCase{
		enabled: true, tickOK: true, remote: syncStatusRemote, namespace: syncStatusNamespace, token: syncStatusSecret,
	})
	if err := d.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	_, _, err = captureOutput(t, func() error { return run([]string{"takeover", "x", "--force"}) })
	ce := requireCLIError(t, err, codeRefused, "")
	if ce.message != "cloud sync was removed" {
		t.Errorf("takeover = %q, want the removal", ce.message)
	}

	seedActorOverTwoCandidates(t)
	if _, _, err := captureOutput(t, func() error { return run([]string{"gate", "claude/p/m", "--for", "1h"}) }); err != nil {
		t.Fatalf("gate: %v", err)
	}
	out, _, err := captureOutput(t, func() error { return run([]string{"gate"}) })
	if err != nil || !strings.Contains(string(out), "claude") {
		t.Errorf("gates = %q, %v, want the one just recorded", out, err)
	}
}

// TestDBSyncEnableTokenResolvesBeforeTheDaemon pins what the client sends, which
// is the only half of the token rule this process owns: the flag beats the
// environment, a flag asked for and left empty falls through to the environment,
// and a token is never rendered into the error a refusal carries.
//
// The case this names and the ordinary ones are one table because they are one
// rule. The daemon holds the stored token and falls back to it, so a bare enable
// is a request with an empty token rather than a refusal here: an enable that
// stopped before the join finished left the mark off, and the retry that resumes
// it is exactly the invocation carrying no token. A machine with nothing stored
// is refused by the daemon, naming both routes, with the code and the text it
// already had.
//
// The mutation is dbSyncEnableToken refusing on intake's own ErrNoToken, which
// sends a resume down a usage error before anything is dialed.
func TestDBSyncEnableTokenResolvesBeforeTheDaemon(t *testing.T) {
	const envToken = "FIXTURE-TOKEN-ENV-cccccccccccccccccccc"
	cases := []struct {
		name      string
		fromStdin bool
		stdin     string
		env       string
		want      []byte
	}{
		{name: "bare", want: nil},
		{name: "stdin", fromStdin: true, stdin: testVerbTokenStdin, want: []byte(testVerbTokenStdin)},
		{name: "env", env: envToken, want: []byte(envToken)},
		// The flag beats the environment, and a flag that was asked for and left
		// empty is not an answer, so the environment still answers.
		{name: "stdin beats env", fromStdin: true, stdin: testVerbTokenStdin, env: envToken, want: []byte(testVerbTokenStdin)},
		{name: "empty stdin falls through to env", fromStdin: true, stdin: "  \n", env: envToken, want: []byte(envToken)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			prev := dbSyncTokenStdin
			dbSyncTokenStdin = &testReader{data: []byte(c.stdin)}
			t.Cleanup(func() { dbSyncTokenStdin = prev })
			t.Setenv(relevosync.EnvToken, c.env)

			token, err := dbSyncEnableToken(dbSyncJoin{}, c.fromStdin)
			if err != nil {
				t.Fatalf("dbSyncEnableToken: %v", err)
			}
			if string(token) != string(c.want) {
				t.Errorf("token = %q, want %q", token, c.want)
			}
		})
	}
}

// TestDBSyncEnableTokenNeverRendersItsValue pins that the one refusal this
// process can still raise about a token carries the routes and nothing else.
// The value is never formatted into an error, so a log line built from one
// cannot leak the credential.
func TestDBSyncEnableTokenNeverRendersItsValue(t *testing.T) {
	prev := dbSyncTokenStdin
	dbSyncTokenStdin = &testReader{err: errors.New("pipe is closed")}
	t.Cleanup(func() { dbSyncTokenStdin = prev })

	_, err := dbSyncEnableToken(dbSyncJoin{}, true)
	if err == nil {
		t.Fatal("a stdin that cannot be read was accepted")
	}
	if strings.Contains(err.Error(), relevosync.SecretToken) {
		t.Errorf("the refusal rendered the secret name from a value it never read: %v", err)
	}
	if !strings.Contains(err.Error(), "relevo db sync enable --token-stdin") {
		t.Errorf("the refusal does not name the flag to fix it: %v", err)
	}
}

// TestDBSyncRetryLineSaysWhenNothingWasMoved pins the --rebuild answer for a
// machine with no replica file: it is not the moved-aside line, which would
// name a folder that holds nothing, and not the plain line, which would hide
// that the rebuild was asked for.
func TestDBSyncRetryLineSaysWhenNothingWasMoved(t *testing.T) {
	t.Parallel()

	got := dbSyncRetryLine(true, "")
	if !strings.Contains(got, "no replica to move aside") {
		t.Errorf("retry --rebuild with nothing moved printed %q", got)
	}
	if got == dbSyncRetryLine(false, "") {
		t.Errorf("retry --rebuild with nothing moved printed the plain line %q", got)
	}
}

type testReader struct {
	data []byte
	off  int
	// err is returned instead of the data when a test wants a pipe that failed
	// rather than one that closed cleanly.
	err error
}

func (r *testReader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	return n, nil
}
