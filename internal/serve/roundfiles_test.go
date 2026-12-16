package serve

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
)

// TestRoundFileGateServesASealedChainCheck pins the round-file resolver's gate
// arm. A served chain runs its acceptance check as a chain step, and that step
// seals the log into a round_file row and removes it from the directory, so a
// member round has nothing at the gate log path. Such a round serves the sealed
// row of the latest check run keyed to it, and a binding outside a chain -- and
// a member round that still has a gate log of its own -- resolves to its gate
// log path as before.
//
// Mutation: drop the chainGateLogPath call from gatePath and the sealed arm
// answers the gate log path, which no file or row answers.
func TestRoundFileGateServesASealedChainCheck(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := createChain(t, env, "shop")
	requireStatus(t, resp, body, http.StatusCreated)

	rt := env.runtime(t)

	// Round 2's check log, sealed the way a chain step seals it: the bytes go
	// into the row and the on-disk log goes away.
	checkPath := rt.Store.CheckLogPath("shop", 2, 1)
	if err := os.WriteFile(checkPath, []byte("chain check output\n"), 0o644); err != nil {
		t.Fatalf("write the check log: %v", err)
	}
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		if err := tx.ChainCheckPut("shop", db.ChainCheckRow{
			Run: 1, Step: "check", Command: "make check", Result: "green", Log: checkPath,
		}); err != nil {
			return err
		}
		return tx.PutRoundFile("shop", 2, checkPath, []byte("chain check output\n"))
	}); err != nil {
		t.Fatalf("seal the check log: %v", err)
	}
	if err := os.Remove(checkPath); err != nil {
		t.Fatalf("remove the sealed check log: %v", err)
	}

	got, known := roundFilePath(rt, "shop", 2, "gate")
	if !known || got != checkPath {
		t.Fatalf("roundFilePath(shop, 2, gate) = (%q, %v), want the sealed check log %q", got, known, checkPath)
	}
	body, err := rt.Store.ReadFile(got)
	if err != nil || string(body) != "chain check output\n" {
		t.Fatalf("the resolved gate reads %q (err %v), want the sealed check body", body, err)
	}

	// A round the chain never checked keeps the gate log path.
	if got, _ := roundFilePath(rt, "shop", 1, "gate"); got != rt.Store.GateLogPath("shop", 1) {
		t.Errorf("roundFilePath(shop, 1, gate) = %q, want the gate log path of an unchecked round", got)
	}

	// A plain binding's gate log still resolves to its file, sealed or not.
	createAndAbsorb(t, env, "nogate")
	plainGate := rt.Store.GateLogPath("nogate", 1)
	if err := os.WriteFile(plainGate, []byte("make check\nPASS\n"), 0o644); err != nil {
		t.Fatalf("write the gate log: %v", err)
	}
	if got, _ := roundFilePath(rt, "nogate", 1, "gate"); got != plainGate {
		t.Errorf("roundFilePath(nogate, 1, gate) = %q, want the plain binding's gate log %q", got, plainGate)
	}
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		return tx.PutRoundFile("nogate", 1, plainGate, []byte("make check\nPASS\n"))
	}); err != nil {
		t.Fatalf("seal the gate log: %v", err)
	}
	if err := os.Remove(plainGate); err != nil {
		t.Fatalf("remove the sealed gate log: %v", err)
	}
	if got, _ := roundFilePath(rt, "nogate", 1, "gate"); got != plainGate {
		t.Errorf("roundFilePath(nogate, 1, gate) = %q with the gate log sealed, want %q", got, plainGate)
	}
}

// TestRoundFileGateServesTheWholeMultiStageLog pins that the gate a round
// serves is the whole log, not a prefix of it. A gate that runs several stages
// prints all of them, and a round that reaches the client through the sealed
// chain-check substitution must carry the last stage too -- a log that stops at
// an earlier stage reads as a chain whose check passed when it had not.
//
// Mutation: cap what the gate arm reads, or resolve the gate to a stage-1 log,
// and the served body stops before the last stage.
func TestRoundFileGateServesTheWholeMultiStageLog(t *testing.T) {
	env := setupTestEnv(t)
	resp, body := createChain(t, env, "shop")
	requireStatus(t, resp, body, http.StatusCreated)
	rt := env.runtime(t)

	var stages []string
	for i := 1; i <= 12; i++ {
		stages = append(stages, fmt.Sprintf("stage %02d running", i))
	}
	// The gate's own tail, past the stage the report says it stopped after.
	stages = append(stages, "running check-comments.sh", "check-comments.sh: ok", "gate green")
	full := strings.Join(stages, "\n") + "\n"

	checkPath := rt.Store.CheckLogPath("shop", 1, 1)
	if err := os.WriteFile(checkPath, []byte(full), 0o644); err != nil {
		t.Fatalf("write the check log: %v", err)
	}
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		if err := tx.ChainCheckPut("shop", db.ChainCheckRow{
			Run: 1, Step: "check", Command: "make check", Result: "green", Log: checkPath,
		}); err != nil {
			return err
		}
		return tx.PutRoundFile("shop", 1, checkPath, []byte(full))
	}); err != nil {
		t.Fatalf("seal the check log: %v", err)
	}
	if err := os.Remove(checkPath); err != nil {
		t.Fatalf("remove the sealed check log: %v", err)
	}

	got, known := roundFilePath(rt, "shop", 1, "gate")
	if !known {
		t.Fatal("roundFilePath(shop, 1, gate) is not a known kind")
	}
	body, err := rt.Store.ReadFile(got)
	if err != nil {
		t.Fatalf("read the served gate: %v", err)
	}
	if string(body) != full {
		t.Errorf("served gate =\n%q\nwant the whole log\n%q", body, full)
	}
}

// TestASavedRoundFileThatCannotBeReadIsNotAMiss pins the answer for a closed round's
// file whose saved contents are damaged or gone. A client takes a 404 for "this round
// has none" and acks the round, and then nothing asks for the file again.
func TestASavedRoundFileThatCannotBeReadIsNotAMiss(t *testing.T) {
	for name, spoil := range map[string]func(path string) error{
		"damaged": func(path string) error { return os.WriteFile(path, []byte("other"), 0o600) },
		"gone":    os.Remove,
	} {
		t.Run(name, func(t *testing.T) {
			env := setupTestEnv(t)
			createAndAbsorb(t, env, "api")
			rt := env.runtime(t)
			b, err := rt.Store.Load("api")
			if err != nil {
				t.Fatal(err)
			}
			b.Serve.ClosedRound = 1
			paths := map[string]string{
				"diff":   rt.Store.DiffPath("api", 1),
				"log":    rt.Store.BuilderLogPath("api", 1),
				"stream": rt.Store.RunnerStreamPath("api", 1),
				"gate":   rt.Store.GateLogPath("api", 1),
			}
			if err := rt.Store.WithLock(func(tx *store.Tx) error {
				if err := tx.Save(b); err != nil {
					return err
				}
				for kind, path := range paths {
					if err := tx.PutRoundFile("api", 1, path, []byte("the "+kind)); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			get := func(kind string, want int) []byte {
				t.Helper()
				resp, body := doSigned(t, env.ts, env.kp, "GET", "/v1/bindings/api/rounds/1/files/"+kind, nil, "")
				requireStatus(t, resp, body, want)
				return body
			}
			for kind := range paths {
				if body := get(kind, http.StatusOK); string(body) != "the "+kind {
					t.Errorf("%s = %q before anything is spoiled", kind, body)
				}
			}
			d, err := rt.Store.DB()
			if err != nil {
				t.Fatal(err)
			}
			stored, err := filepath.Glob(filepath.Join(db.FilesDir(d.Dir()), "??", "*"))
			if err != nil || len(stored) != len(paths) {
				t.Fatalf("stored files = %v, %v; want %d", stored, err, len(paths))
			}
			for _, path := range stored {
				if err := spoil(path); err != nil {
					t.Fatal(err)
				}
			}
			for kind := range paths {
				get(kind, http.StatusInternalServerError)
			}
			get("report", http.StatusNotFound)
		})
	}
}

// TestAReportThatWillNeverReadIsAMiss pins the answer for what a runner left in place
// of its report. The round closes all the same, and only a 404 makes the client halt for
// a human: any other answer is tried again on every tick.
func TestAReportThatWillNeverReadIsAMiss(t *testing.T) {
	for name, leave := range map[string]func(t *testing.T, path string) error{
		"symlink": func(t *testing.T, path string) error {
			target := filepath.Join(t.TempDir(), "elsewhere.md")
			if err := os.WriteFile(target, []byte("elsewhere\n"), 0o600); err != nil {
				return err
			}
			return os.Symlink(target, path)
		},
		"directory": func(_ *testing.T, path string) error { return os.Mkdir(path, 0o700) },
		"no permission": func(t *testing.T, path string) error {
			if os.Geteuid() == 0 {
				t.Skip("root reads every file")
			}
			return os.WriteFile(path, []byte("the report\n"), 0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupTestEnv(t)
			form, ct := makeRoundForm(t, 1, "# Plan 1", createAndAbsorb(t, env, "api"))
			resp, body := doSigned(t, env.ts, env.kp, "POST", "/v1/bindings/api/rounds", form, ct)
			requireStatus(t, resp, body, http.StatusCreated)

			rt := env.runtime(t)
			if err := leave(t, rt.Store.ReportPath("api", 1)); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(rt.Store.DonePath("api", 1), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			env.runner.setAlive(false)
			for range 2 {
				if err := env.srv.Tick(context.Background()); err != nil {
					t.Fatalf("tick: %v", err)
				}
			}
			b, err := rt.Store.Load("api")
			if err != nil {
				t.Fatal(err)
			}
			if b.Serve.ClosedRound != 1 {
				t.Fatalf("closed round = %d, want 1", b.Serve.ClosedRound)
			}

			resp, body = doSigned(t, env.ts, env.kp, "GET", "/v1/bindings/api/rounds/1/files/report", nil, "")
			requireStatus(t, resp, body, http.StatusNotFound)
			if !strings.Contains(string(body), "file not found") {
				t.Errorf("body = %s, want the answer for a missing file", body)
			}
		})
	}
}
