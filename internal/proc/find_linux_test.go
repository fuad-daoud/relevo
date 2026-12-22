package proc

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/spawn"
)

// startSupervisor runs script the way Start runs a builder: in a session of its own,
// under the supervisor's name, with the token in its environment.
func startSupervisor(t *testing.T, token spawn.Token, name, script string) int {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script, name, "")
	cmd.Env = append(os.Environ(), spawn.TokenEnv+"="+string(token))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	pid := cmd.Process.Pid
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL) // the whole session is this test's
		<-done
	})
	return pid
}

func testToken(t *testing.T) spawn.Token {
	t.Helper()
	token, err := spawn.NewToken()
	if err != nil {
		t.Fatalf("NewToken: %v", err)
	}
	return token
}

// childOf waits for a child of pid and returns it.
func childOf(t *testing.T, pid int) int {
	t.Helper()
	for range 200 {
		raw, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "task", strconv.Itoa(pid), "children"))
		if f := strings.Fields(string(raw)); len(f) > 0 {
			child, err := strconv.Atoi(f[0])
			if err != nil {
				t.Fatalf("children of %d: %q", pid, raw)
			}
			return child
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("process %d has no child", pid)
	return 0
}

func find(t *testing.T, token spawn.Token) (spawn.ProcHandle, bool) {
	t.Helper()
	r := New()
	h, ok, err := r.FindByToken(context.Background(), spawn.TokenQuery{Token: token, Site: r.Site()})
	if err != nil {
		t.Fatalf("FindByToken: %v", err)
	}
	return h, ok
}

// TestFindByTokenFindsWhatStartMade pins that the handle found is the one Start gave,
// the start time included, and that the builder does not see the token.
func TestFindByTokenFindsWhatStartMade(t *testing.T) {
	dir := t.TempDir()
	stream := filepath.Join(dir, "stream")
	token := testToken(t)
	r := New()
	started, err := r.Start(context.Background(), spawn.ProcSpec{
		Dir: dir, Argv: []string{"sh", "-c", "env; echo ready; sleep 60"}, LogPath: stream, StreamPath: stream, Token: token,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-started.PID, syscall.SIGKILL) })
	for range 300 {
		if raw, _ := os.ReadFile(stream); strings.Contains(string(raw), "ready") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	raw, err := os.ReadFile(stream)
	if err != nil || !strings.Contains(string(raw), "ready") {
		t.Fatalf("the builder did not start: %q, %v", raw, err)
	}
	if strings.Contains(string(raw), string(token)) || strings.Contains(string(raw), spawn.TokenEnv) {
		t.Errorf("the builder's environment holds the token:\n%s", raw)
	}
	got, ok := find(t, token)
	if !ok || got.PID != started.PID || !got.StartedAt.Equal(started.StartedAt) {
		t.Errorf("FindByToken = %+v, %v, want %+v", got, ok, started)
	}
}

func TestFindByTokenMeansTheRunnerNotItsChild(t *testing.T) {
	token := testToken(t)
	pid := startSupervisor(t, token, supervisorName, "sleep 60 & wait")
	child := childOf(t, pid)
	// The system shows no environment while the child becomes its own program.
	var env []byte
	for range 200 {
		var err error
		if env, err = os.ReadFile(filepath.Join("/proc", strconv.Itoa(child), "environ")); err != nil {
			t.Fatal(err)
		}
		if len(env) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(string(env), string(token)) {
		t.Fatal("the child did not inherit the token")
	}
	if got, ok := find(t, token); !ok || got.PID != pid {
		t.Fatalf("FindByToken = %+v, %v, want the runner %d", got, ok, pid)
	}

	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill: %v", err)
	}
	for range 200 {
		if alive, err := New().Alive(context.Background(), spawn.ProcHandle{PID: pid, StartedAt: time.Now()}); err == nil && !alive {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got, ok := find(t, token); ok {
		t.Errorf("FindByToken = %+v with the runner dead and its child alive, want none", got)
	}
}

// TestFindByTokenLooksInTheScopeFirst: of two processes with the token the older one is
// the runner, unless the scope names the other. A scope that says nothing decides nothing.
func TestFindByTokenLooksInTheScopeFirst(t *testing.T) {
	token := testToken(t)
	older := startSupervisor(t, token, supervisorName, "sleep 60 & wait")
	time.Sleep(30 * time.Millisecond) // the start times are in hundredths of a second
	younger := startSupervisor(t, token, supervisorName, "sleep 60 & wait")
	childOf(t, older)
	childOf(t, younger)

	bin, group := t.TempDir(), t.TempDir()
	procs := filepath.Join(group, "cgroup.procs")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	argv := filepath.Join(bin, "argv")
	for name, tc := range map[string]struct {
		unit, script, procs string
		want                int
	}{
		"the scope has it":     {"u1", "echo /../../.." + group, "1\nnone\n" + strconv.Itoa(younger) + "\n", younger},
		"the scope is another": {"u1", "echo /../../.." + group, "1\n", older},
		"the scope is gone":    {"u1", "echo /../../.." + group + "/gone", "", older},
		"no such unit":         {"u1", "echo", strconv.Itoa(younger), older},
		"systemd does not say": {"u1", "echo /../../.." + group + "; exit 1", strconv.Itoa(younger), older},
		"it asked for none":    {"", "echo /../../.." + group, strconv.Itoa(younger), older},
	} {
		t.Run(name, func(t *testing.T) {
			script := "#!/bin/sh\necho \"$@\" > " + argv + "\n" + tc.script + "\n"
			if err := errors.Join(os.RemoveAll(argv), os.WriteFile(procs, []byte(tc.procs), 0o644),
				os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o755)); err != nil {
				t.Fatal(err)
			}
			r := New()
			h, found, err := r.FindByToken(context.Background(), spawn.TokenQuery{Token: token, Unit: tc.unit, Site: r.Site()})
			if err != nil || !found || h.PID != tc.want {
				t.Errorf("FindByToken = %+v, %t, %v, want %d (older %d, younger %d)", h, found, err, tc.want, older, younger)
			}
			asked, _ := os.ReadFile(argv)
			if strings.Contains(string(asked), string(token)) || (tc.unit != "") != strings.Contains(string(asked), ScopeUnitFileName("u1")) {
				t.Errorf("systemctl was asked %q", asked)
			}
		})
	}
}

// TestAMatchThatEndsIsNoRunner: between the look and the answer the process may go, or
// ps may not say when it started, which a pid without its start time must not hide.
func TestAMatchThatEndsIsNoRunner(t *testing.T) {
	token := testToken(t)
	pid := startSupervisor(t, token, supervisorName, "sleep 60 & wait")
	r := New()
	if _, found, err := r.handleOfMatch(context.Background(), match{found: true, pid: spawn.EndedPID}); found || err != nil {
		t.Errorf("a match that ended = %t, %v, want none", found, err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, found, err := r.handleOfMatch(context.Background(), match{found: true, pid: pid}); found || !errors.Is(err, spawn.ErrRunnerUnknown) {
		t.Errorf("a match without ps = %t, %v, want unknown", found, err)
	}
}

// TestFindByTokenPassesOverAForkOfTheRunner: the supervisor's own background shell
// has its command line and its environment, and can outlive it.
func TestFindByTokenPassesOverAForkOfTheRunner(t *testing.T) {
	token := testToken(t)
	pid := startSupervisor(t, token, supervisorName, "( while :; do sleep 1; done ) & wait")
	fork := childOf(t, pid)
	if m, err := (finder{root: "/proc", entry: []byte(spawn.TokenEnv + "=" + string(token))}).look(fork); err != nil || m.found {
		t.Errorf("look at the fork = %+v, %v, want no match", m, err)
	}
}

func TestFindByTokenIgnoresAProcessThatIsNoSupervisor(t *testing.T) {
	token := testToken(t)
	startSupervisor(t, token, "something-else", "sleep 60 & wait")
	if got, ok := find(t, token); ok {
		t.Errorf("FindByToken = %+v, want none", got)
	}
}

// TestFindByTokenAcrossSites pins what the place of the start decides alone.
func TestFindByTokenAcrossSites(t *testing.T) {
	r := New()
	boot, ns, uid, ok := siteParts(r.Site())
	if !ok {
		t.Fatalf("Site = %q", r.Site())
	}
	token := testToken(t)
	startSupervisor(t, token, supervisorName, "sleep 60 & wait")
	for name, tc := range map[string]struct {
		site    string
		unknown bool
	}{
		"another boot":       {site: "other " + ns + " " + uid},
		"another namespace":  {site: boot + " pid:[1] " + uid, unknown: true},
		"nothing written":    {site: "", unknown: true},
		"a site of one word": {site: boot, unknown: true},
	} {
		t.Run(name, func(t *testing.T) {
			h, found, err := r.FindByToken(context.Background(), spawn.TokenQuery{Token: token, Site: tc.site})
			if found || errors.Is(err, spawn.ErrRunnerUnknown) != tc.unknown || (err != nil) != tc.unknown {
				t.Errorf("FindByToken = %+v, %v, %v, want unknown %v", h, found, err, tc.unknown)
			}
		})
	}
	if os.Getuid() != 0 {
		_, found, err := r.FindByToken(context.Background(), spawn.TokenQuery{Token: testToken(t), Site: boot + " " + ns + " 1"})
		if found || !errors.Is(err, spawn.ErrRunnerUnknown) {
			t.Errorf("FindByToken of another user's start = %v, %v, want unknown", found, err)
		}
	}
	if _, found, err := r.FindByToken(context.Background(), spawn.TokenQuery{Site: r.Site()}); found || !errors.Is(err, spawn.ErrRunnerUnknown) {
		t.Errorf("FindByToken without a token = %v, %v, want unknown", found, err)
	}
}

// fakeProc writes one process folder.
func fakeProc(t *testing.T, root string, pid int, cmdline, environ, stat string) string {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	for name, body := range map[string]string{"cmdline": cmdline, "environ": environ, "stat": stat} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	return dir
}

func statLine(pid, session, ticks int) string {
	return strconv.Itoa(pid) + " (a ) b) S 1 1 " + strconv.Itoa(session) + strings.Repeat(" 0", 15) + " " + strconv.Itoa(ticks) + " 0 0"
}

// TestScanWithAnUnreadableProcess pins that a process that may be the runner and
// cannot be read makes the answer unknown, unless the runner itself was found.
func TestScanWithAnUnreadableProcess(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	const entry = spawn.TokenEnv + "=abc"
	root := t.TempDir()
	closed := fakeProc(t, root, 10, "sh\x00"+supervisorName+"\x00", entry+"\x00", statLine(10, 10, 5))
	if err := os.Chmod(filepath.Join(closed, "environ"), 0); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	fakeProc(t, root, 11, "vim\x00", "", statLine(11, 11, 5))
	f := finder{entry: []byte(entry), root: root, sameUser: true}
	if m, _, err := f.scan(); m.found || !errors.Is(err, spawn.ErrRunnerUnknown) {
		t.Errorf("scan = %+v, %v, want unknown", m, err)
	}
	fakeProc(t, root, 13, "sh\x00"+supervisorName+"\x00", "A=b\x00"+entry+"\x00", statLine(13, 13, 90))
	fakeProc(t, root, 14, "sh\x00"+supervisorName+"\x00", entry+"\x00", statLine(14, 14, 20))
	fakeProc(t, root, 15, "sh\x00"+supervisorName+"\x00", entry+"0\x00", statLine(15, 15, 1))
	if m, _, err := f.scan(); err != nil || m.pid != 14 {
		t.Errorf("scan = %+v, %v, want the older of the two matches, 14", m, err)
	}

	if err := os.Chmod(filepath.Join(closed, "cmdline"), 0); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	if _, err := f.look(10); !errors.Is(err, spawn.ErrRunnerUnknown) {
		t.Errorf("look at a hidden command line = %v, want unknown", err)
	}
	f.root = filepath.Join(root, "missing")
	if _, _, err := f.scan(); !errors.Is(err, spawn.ErrRunnerUnknown) {
		t.Errorf("scan without /proc = %v, want unknown", err)
	}
}

// TestLookAtAnotherUsersProcess: init is root's, and its status says so.
func TestLookAtAnotherUsersProcess(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("init is this user's")
	}
	if !ownedByOther("/proc/1") {
		t.Error("ownedByOther(init) = false")
	}
	if ownedByOther("/proc/self") || ownedByOther("/proc/none") {
		t.Error("ownedByOther is true for this process or for none")
	}
}

func TestParseStatSessionRefusesAShortLine(t *testing.T) {
	for _, line := range []string{"", "1 (x) S 1 1", strings.Replace(statLine(1, 2, 3), " 2 ", " x ", 1)} {
		if s, ticks, ok := parseStatSession(line); ok {
			t.Errorf("parseStatSession(%q) = %d, %d, true", line, s, ticks)
		}
	}
	if s, ticks, ok := parseStatSession(statLine(4, 7, 99)); !ok || s != 7 || ticks != 99 {
		t.Errorf("parseStatSession = %d, %d, %v, want 7, 99", s, ticks, ok)
	}
}

const unreadableEnviron = "refused"

// procTree is a /proc of one process, as the steps of a start show it.
type procTree struct {
	t    *testing.T
	root string
}

func (p procTree) show(exe, cmdline, environ, threads string) {
	p.t.Helper()
	dir := filepath.Join(p.root, "70")
	if err := errors.Join(os.RemoveAll(dir), os.MkdirAll(dir, 0o755)); err != nil {
		p.t.Fatal(err)
	}
	stat := "70 (a b) S 1 70 70 0 0 0 0 0 0 0 0 0 0 0 0 0 " + threads + " 0 555"
	for name, body := range map[string]string{"cmdline": cmdline, "environ": environ, "stat": stat} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			p.t.Fatal(err)
		}
	}
	if environ == unreadableEnviron {
		if err := os.Chmod(filepath.Join(dir, "environ"), 0); err != nil {
			p.t.Fatal(err)
		}
	}
	if exe != "" {
		if err := os.Symlink(exe, filepath.Join(dir, "exe")); err != nil {
			p.t.Fatal(err)
		}
	}
}

// TestSearchWaitsForAChildThatIsNotTheSupervisorYet covers a relevo that was killed
// between the fork and the exec of a start. "Not running" would start the round again
// beside the child.
func TestSearchWaitsForAChildThatIsNotTheSupervisorYet(t *testing.T) {
	const self, entry = "/bin/relevo", spawn.TokenEnv + "=t"
	supervisor := "/bin/sh\x00-c\x00x\x00" + supervisorName + "\x00"
	type look struct{ exe, cmdline, environ, threads string }
	fork := look{self, "relevo\x00daemon\x00", "A=1", "1"}
	ready := look{"/bin/sh", supervisor, "A=1\x00" + entry + "\x00", "1"}
	hidden := look{"/bin/sh", supervisor, unreadableEnviron, "1"}
	for name, tc := range map[string]struct {
		looks   []look
		found   bool
		unknown bool
		pauses  int
	}{
		"slow to run its program": {[]look{fork, fork, fork, fork, ready}, true, false, 4},
		"relevo was updated":      {[]look{{self + " (deleted)", "relevo\x00", "A=1", "1"}, fork, fork, ready}, true, false, 3},
		"no command line yet":     {[]look{fork, {"/bin/sh", "", "", "1"}, {"/bin/sh", "", "", "1"}, ready}, true, false, 3},
		"no environment yet":      {[]look{fork, {"/bin/sh", supervisor, "", "1"}, {"/bin/sh", supervisor, "", "1"}, ready}, true, false, 3},
		"refused for a moment":    {[]look{hidden, hidden, ready}, true, false, 2},
		"refused, then early":     {[]look{hidden, fork, ready}, true, false, 2},
		"refused and not it":      {[]look{hidden, {"/bin/git", "git\x00", "A=1", "1"}}, false, false, 1},
		"always refused":          {[]look{hidden}, false, true, unreadableLooks - 1},
		"never gets there":        {[]look{fork}, false, true, findLooks - 1},
		"runs something else":     {[]look{fork, {"/bin/git", "git\x00", "A=1", "1"}}, false, false, 1},
		"another relevo":          {[]look{{self, "relevo\x00daemon\x00", "A=1", "9"}}, false, false, 1},
		"ended or the kernel's":   {[]look{{"", "", "", "1"}}, false, false, 1},
		// It was not there when the dead relevo could still start something.
		"a child of a living one": {[]look{{"/bin/git", "git\x00", "A=1", "1"}, fork}, false, false, 1},
	} {
		t.Run(name, func(t *testing.T) {
			if os.Getuid() == 0 && slices.Contains(tc.looks, hidden) {
				t.Skip("root reads every file")
			}
			p := procTree{t: t, root: t.TempDir()}
			pauses := 0
			show := func() {
				l := tc.looks[min(pauses, len(tc.looks)-1)]
				p.show(l.exe, l.cmdline, l.environ, l.threads)
			}
			show()
			m, err := finder{entry: []byte(entry), root: p.root, sameUser: true, self: self}.search(func() { pauses++; show() })
			if m.found != tc.found || errors.Is(err, spawn.ErrRunnerUnknown) != tc.unknown || (err != nil) != tc.unknown {
				t.Errorf("search = %+v, %v; want found %t, unknown %t", m, err, tc.found, tc.unknown)
			}
			if pauses != tc.pauses {
				t.Errorf("looked again %d times, want %d", pauses, tc.pauses)
			}
		})
	}
}

// TestSearchWithoutProcessesToReadIsUnknown: no list of processes is not an empty one.
func TestSearchWithoutProcessesToReadIsUnknown(t *testing.T) {
	f := finder{entry: []byte("x"), root: filepath.Join(t.TempDir(), "missing"), sameUser: true}
	if m, err := f.search(func() {}); m.found || !errors.Is(err, spawn.ErrRunnerUnknown) {
		t.Errorf("search = %+v, %v, want unknown", m, err)
	}
}
