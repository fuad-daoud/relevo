package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// refusedOpen is the failure an open hands the verbs where the state directory
// takes no writes.
func refusedOpen(errno syscall.Errno) error {
	path := db.SharedPath(db.StoresDir("/state"))
	return fmt.Errorf("db: open %s: %w: %w", path, db.ErrOpen,
		db.NotWritable(&os.PathError{Op: "open", Path: path + ".lock", Err: errno}))
}

func TestWriteErrorNamesTheSandbox(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EACCES, syscall.EPERM, syscall.EROFS} {
		t.Run(errno.Error(), func(t *testing.T) {
			err := writeError(refusedOpen(errno))

			var ce *cliError
			if !errors.As(err, &ce) {
				t.Fatalf("writeError(%v) is not a coded error", err)
			}
			if ce.code != codeOwnerSandboxDenied {
				t.Errorf("code = %q, want %q", ce.code, codeOwnerSandboxDenied)
			}
			for _, want := range []string{"muse --yolo", "muse --disable-sandbox", "MCP"} {
				if !strings.Contains(ce.next, want) {
					t.Errorf("next = %q, want it to name %q", ce.next, want)
				}
			}
			if strings.Contains(ce.next, "bugreport") {
				t.Errorf("next = %q, want no bugreport hint", ce.next)
			}

			var ec exitCodeErr
			if !errors.As(err, &ec) || ec.code != 1 {
				t.Errorf("exit = %v, want 1", err)
			}
		})
	}
}

// TestWriteErrorKeepsOtherOpenFailuresInternal pins that only a refused write
// blames the shell: any other failure to open is still a report.
func TestWriteErrorKeepsOtherOpenFailuresInternal(t *testing.T) {
	for _, cause := range []error{syscall.ENOENT, syscall.ENOSPC, db.ErrBusy} {
		err := writeError(fmt.Errorf("db: open: %w: %w", db.ErrOpen, db.NotWritable(cause)))
		_ = requireCLIError(t, err, codeInternal, "relevo bugreport")
	}
}

// TestWriteErrorKeepsACodedError covers a write path that already chose its
// code and hint: classifying it again would answer internal.
func TestWriteErrorKeepsACodedError(t *testing.T) {
	coded := fmt.Errorf("outer: %w", failNext(codeConflict, "relevo status", "taken"))
	got := writeError(coded)
	_ = requireCLIError(t, got, codeConflict, "relevo status")
	if got.Error() != coded.Error() {
		t.Errorf("writeError = %q, want %q unchanged", got, coded)
	}
}

func TestNotWritableHumanAndJSONCarryCodeAndHint(t *testing.T) {
	err := writeError(refusedOpen(syscall.EACCES))

	var human bytes.Buffer
	if code := report(&human, err, false); code != 1 {
		t.Errorf("human exit = %d, want 1", code)
	}
	line := human.String()
	if !strings.HasPrefix(line, "relevo: owner_sandbox_denied: ") {
		t.Errorf("human line = %q, want the new code first", line)
	}
	if !strings.Contains(line, "next: relevo verbs need an unsandboxed shell") {
		t.Errorf("human line = %q, want the sandbox hint", line)
	}
	if strings.Contains(line, "bugreport") {
		t.Errorf("human line = %q, want no bugreport line", line)
	}

	var doc bytes.Buffer
	if code := report(&doc, err, true); code != 1 {
		t.Errorf("json exit = %d, want 1", code)
	}
	if n := bytes.Count(doc.Bytes(), []byte("\n")); n != 1 {
		t.Errorf("envelope spans %d lines, want 1: %q", n, doc.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(doc.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal envelope %q: %v", doc.String(), err)
	}
	if env.Error.Code != codeOwnerSandboxDenied {
		t.Errorf("envelope code = %q, want %q", env.Error.Code, codeOwnerSandboxDenied)
	}
	if env.Error.Next != catalog[codeOwnerSandboxDenied].next {
		t.Errorf("envelope next = %q, want the catalog hint", env.Error.Next)
	}
}

// TestFailReclassifiesNotWritableInternal pins the central constructor rule: a
// failure built as internal whose arguments -- or failWrap cause -- carry
// db.ErrNotWritable is built as owner_sandbox_denied with that code's catalog
// next. A plain internal keeps internal and the bugreport hint, and any other
// code is untouched.
func TestFailReclassifiesNotWritableInternal(t *testing.T) {
	e := fmt.Errorf("status: %w", refusedOpen(syscall.EPERM))
	wantNext := catalog[codeOwnerSandboxDenied].next

	ce := requireCLIError(t, fail(codeInternal, "%v", e), codeOwnerSandboxDenied, wantNext)
	if ce.message != fmt.Sprintf("%v", e) {
		t.Errorf("message = %q, want the formatted text unchanged", ce.message)
	}
	_ = requireCLIError(t, failNext(codeInternal, "relevo bugreport", "%v", e), codeOwnerSandboxDenied, wantNext)
	_ = requireCLIError(t, failWrap(codeInternal, e, "relevo could not build the runtime"), codeOwnerSandboxDenied, wantNext)

	_ = requireCLIError(t, fail(codeInternal, "%v", errors.New("boom")), codeInternal, "relevo bugreport")
	_ = requireCLIError(t, fail(codeUsage, "%v", e), codeUsage, "relevo help")
}

// TestAnUnwritableStateDirectory runs real verbs where a harness's sandbox
// leaves them: with the database there and with none yet.
func TestAnUnwritableStateDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes past file permissions")
	}
	for _, seeded := range []bool{true, false} {
		t.Run(fmt.Sprintf("seeded=%v", seeded), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("XDG_STATE_HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
			t.Setenv("HOME", home)
			root := machineRoot()
			if err := os.MkdirAll(root, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if seeded {
				d, err := openDBDirect(machineRoot())
				if err != nil {
					t.Fatalf("seed the database: %v", err)
				}
				if err := d.Close(); err != nil {
					t.Fatalf("close: %v", err)
				}
				stores := db.StoresDir(root)
				if err := os.Remove(db.SharedPath(stores) + ".lock"); err != nil {
					t.Fatalf("remove the lock file: %v", err)
				}
				forbidWrites(t, stores)
			}
			forbidWrites(t, root)

			for _, verb := range []string{"status", "wait"} {
				_, _, err := captureOutput(t, func() error { return run([]string{verb, "--name", "x"}) })
				if verb == "wait" {
					err = writeError(err)
				}
				_ = requireCLIError(t, err, codeOwnerSandboxDenied, catalog[codeOwnerSandboxDenied].next)
			}

			devnull, err := os.Open(os.DevNull)
			if err != nil {
				t.Fatal(err)
			}
			stdin := os.Stdin
			os.Stdin = devnull
			t.Cleanup(func() { os.Stdin = stdin; _ = devnull.Close() })
			stdout, stderr, err := captureOutput(t, func() error { return run([]string{"status", "--line"}) })
			if err != nil || len(stdout) != 0 || len(stderr) != 0 {
				t.Errorf("status --line = %v with %q and %q, want silence in a prompt", err, stdout, stderr)
			}
		})
	}
}

// forbidWrites takes dir's write permission until the test is over.
func forbidWrites(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
}

// TestAnUnwritableHomeHasNoStateDirectory covers the first verb ever run from
// inside a sandbox: the directory itself cannot be made.
func TestAnUnwritableHomeHasNoStateDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes past file permissions")
	}
	home := t.TempDir()
	if err := os.Chmod(home, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(home, 0o700) })
	if _, err := openDBDirect(filepath.Join(home, "relevo")); !errors.Is(err, db.ErrNotWritable) {
		t.Errorf("open under an unwritable home = %v, want ErrNotWritable", err)
	}
}
