package machinesync

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// The folder a re-executed test binary works on, and the step it dies at, 0 for one that only
// counts them.
const (
	killDirEnv  = "RELEVO_KILL_CHILD_DIR"
	killStepEnv = "RELEVO_KILL_CHILD_STEP"
)

// TestKillAtEveryStepOfReceiving kills a process at each step the database and the files
// folder take while it receives a list that has every kind, a kind nobody knows, a value
// that no row can hold and a setting that loses. What is left must be whole: each entry that
// is here has done what it says, and its stamp is one that this machine stamps after. The
// next process must get to the end from there.
func TestKillAtEveryStepOfReceiving(t *testing.T) {
	if dir := os.Getenv(killDirEnv); dir != "" {
		receiveUntilKilled(t, dir)
		return
	}
	t.Parallel()
	from := t.TempDir()
	writeBothSides(t, from)

	steps, done := killChild(t, copied(t, from), 0)
	if !done {
		t.Fatalf("a child that is not killed did not get to the end: %v", steps)
	}
	for _, step := range []string{"begun", "write", "commit", "committed", "rename"} {
		if !slices.Contains(steps, step) {
			t.Errorf("no step %q in %v", step, steps)
		}
	}
	for n := range steps {
		t.Run(strconv.Itoa(n+1)+" "+steps[n], func(t *testing.T) {
			t.Parallel()
			dir := copied(t, from)
			if at, done := killChild(t, dir, n+1); done {
				t.Fatalf("the child was not killed: %v", at)
			}
			a, b := bothSides(t, dir)
			b.whole(a)
			exchange(a, b)
			b.whole(a)
			equal(a, b)
			if got, want := len(b.waiting()), 3; got != want {
				t.Errorf("%d entries wait, want %d", got, want)
			}
			if told, err := b.db.Conflicts(); err != nil || len(told) != 1 {
				t.Errorf("conflicts = %+v, %v, want one", told, err)
			}
		})
	}
}

// bothSides opens the two machines under dir, which must be paired.
func bothSides(t *testing.T, dir string) (a, b *machine) {
	return machineAt(t, "laptop", filepath.Join(dir, "laptop")), machineAt(t, "zen", filepath.Join(dir, "zen"))
}

func writeBothSides(t *testing.T, dir string) {
	a, b := bothSides(t, dir)
	pair(a, b)
	exchange(a, b)
	a.set(config.Servers, serverTwo)
	b.now = b.now.Add(1)
	b.set(config.Servers, serverOne)
	for deliver(b, a) > 0 {
	}
	a.now = a.now.Add(time.Hour) // its stamps are ahead of all that b made, and b has to see them
	a.livesALittle()
	drawing := a.put("a drawing")
	a.write(func(t *db.Tx) error {
		if _, err := changes.Append(t, a.now, "drawing", "d1", map[string]string{"file": drawing.Hash}, []string{drawing.Hash}); err != nil {
			return err
		}
		_, err := changes.Append(t, a.now, entry.KindSetting, "weather", entry.Setting{Value: `{"rain":1}`, Stamp: hlc.At(a.now)}, nil)
		return err
	})
	a.copies(a.sign(a.own().List, a.own(), entry.KindBinding, "bad", `{"name":"../x"}`))
	a.close()
	b.close()
}

// whole fails unless what is here of another machine's list is all done, files included.
func (m *machine) whole(from *machine) {
	m.t.Helper()
	if wrong := dbtest.Miscopied(m.t, m.db); len(wrong) > 0 {
		m.t.Errorf("the rows are behind the list:\n%s", strings.Join(wrong, "\n"))
	}
	has, _, err := m.db.ListOf(from.own().List)
	m.must(err)
	var last hlc.Stamp
	for _, e := range m.entries(has.List, 0) {
		for _, hash := range e.Files {
			if ok, err := m.files.Has(hash); err != nil || !ok {
				m.t.Errorf("entry %d is here and its file %s is not: %v", e.Number, hash, err)
			}
		}
		if e.Kind == entry.KindLimit || e.Kind == entry.KindSetting {
			var v struct {
				Stamp hlc.Stamp `json:"stamp,string"`
			}
			m.must(decode(e, &v))
			last = max(last, v.Stamp)
		}
	}
	m.write(func(t *db.Tx) error {
		next, err := hlc.Next(t.Clock(), startedAt)
		if err == nil && next <= last {
			err = fmt.Errorf("the next stamp is %s, after having seen %s", next, last)
		}
		return err
	})
}

// copied is a copy of a folder, as a backup of it would be.
func copied(t *testing.T, from string) string {
	t.Helper()
	to := t.TempDir()
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
	return to
}

// killChild receives in another process until that dies at a step. It returns the steps the
// process took and whether it got to the end.
func killChild(t *testing.T, dir string, at int) (steps []string, done bool) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestKillAtEveryStepOfReceiving$", "-test.v")
	cmd.Env = append(os.Environ(), killDirEnv+"="+dir, killStepEnv+"="+strconv.Itoa(at))
	out, err := cmd.CombinedOutput()
	for line := range strings.Lines(string(out)) {
		if name, ok := strings.CutPrefix(strings.TrimSpace(line), "step: "); ok {
			steps = append(steps, name)
		}
	}
	if err != nil && (at == 0 || len(steps) != at) {
		t.Fatalf("the child: %v\n%s", err, out)
	}
	return steps, err == nil
}

func receiveUntilKilled(t *testing.T, dir string) {
	last, err := strconv.Atoi(os.Getenv(killStepEnv))
	if err != nil {
		t.Fatal(err)
	}
	a, b := bothSides(t, dir)
	var mu sync.Mutex
	taken := 0
	step := func(name string) {
		// Never unlocked by the last one, so no other goroutine gets any further.
		mu.Lock()
		fmt.Printf("\nstep: %s\n", name)
		if taken++; taken != last {
			mu.Unlock()
			return
		}
		me, err := os.FindProcess(os.Getpid())
		if err == nil {
			err = me.Kill()
		}
		if err != nil {
			panic(err)
		}
		select {}
	}
	db.Step, filestore.Step = step, step
	for deliver(a, b) > 0 {
	}
	b.must(Settle(b.deps()))
	db.Step, filestore.Step = func(string) {}, func(string) {}
}
