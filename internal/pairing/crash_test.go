package pairing

import (
	"errors"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// atStep is called at each step of a write. db.Step is set to it once, because listeners of
// other tests may still be reading it.
var atStep atomic.Pointer[func()]

func watchSteps() {
	db.Step = func(string) {
		if f := atStep.Load(); f != nil {
			(*f)()
		}
	}
}

// stopAt ends whatever goroutine takes the nth step of a write, and returns a function that
// reports whether one did. A step in the listener ends the request, as the process that
// answers it would.
func stopAt(t *testing.T, n int32) (stopped func() bool) {
	t.Helper()
	var taken atomic.Int32
	f := func() {
		if taken.Add(1) == n {
			panic("stopped")
		}
	}
	atStep.Store(&f)
	t.Cleanup(func() { atStep.Store(nil) })
	return func() bool {
		atStep.Store(nil)
		return taken.Load() >= n
	}
}

// inviteAndJoin runs the two commands, the second one again when it is told to.
func inviteAndJoin(zen, laptop *home) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.New("stopped")
		}
	}()
	to := zen.offer()
	if _, err = laptop.join(to); errors.Is(err, ErrStartAgain) {
		_, err = laptop.join(to)
	}
	return err
}

// TestAPairingThatStopsAnywhereIsMendedByTheSameCommands ends one of the two machines at each
// step that either of them writes in, restarts both, and runs the same two commands.
func TestAPairingThatStopsAnywhereIsMendedByTheSameCommands(t *testing.T) {
	for name, equal := range map[string]bool{"other keys": false, "equal keys": true} {
		t.Run(name, func(t *testing.T) {
			steps := int32(0)
			for n := int32(1); ; n++ {
				done := false
				t.Run(strconv.Itoa(int(n)), func(t *testing.T) {
					zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
					zen.giveServers("contabo")
					if equal {
						laptop.giveKey(zen.self().Key)
					}
					laptop.giveServers("contabo")
					stopped := stopAt(t, n)
					err := inviteAndJoin(zen, laptop)
					if !stopped() {
						if err != nil {
							t.Fatalf("with no stop = %v", err)
						}
						done = true
						return
					}
					zen.restart()
					laptop.restart()
					if err := zen.settle(); err != nil {
						t.Fatal(err)
					}
					zen.verifies()
					laptop.verifies()
					if len(laptop.listed()) > 1 && len(zen.listed()) < 2 {
						t.Error("the laptop trusts a machine that does not know it")
					}

					if err := inviteAndJoin(zen, laptop); err != nil {
						t.Fatalf("the same commands again = %v", err)
					}
					zen.trusts(laptop, false)
					laptop.trusts(zen, true)
					if zen.self().Key.Public.Equal(laptop.self().Key.Public) {
						t.Error("both have one key")
					}
					if _, invited, err := zen.Invite(); err != nil || invited {
						t.Errorf("an invite is left: %t, %v", invited, err)
					}
				})
				if done || t.Failed() {
					break
				}
				steps = n
			}
			if steps < 20 {
				t.Errorf("only %d steps were tried", steps)
			}
		})
	}
}

// TestARemovalThatStopsAnywhereIsFinishedByTheSameCommand ends a removal at each of its steps.
// The machine is trusted as before or not at all, and the same command finishes it.
func TestARemovalThatStopsAnywhereIsFinishedByTheSameCommand(t *testing.T) {
	for n := int32(1); ; n++ {
		done := false
		t.Run(strconv.Itoa(int(n)), func(t *testing.T) {
			zen := newHome(t, "zen")
			zen.giveServers("contabo")
			them := machine(t, "laptop")
			if err := zen.SavePeer(Peer{ID: them.ID, Name: them.Name, Key: them.Key.Public, PairedAt: start}, zen.self().Key.Public); err != nil {
				t.Fatal(err)
			}
			stopped := stopAt(t, n)
			func() {
				defer func() { _ = recover() }()
				if _, err := zen.Remove("laptop"); err != nil {
					t.Error(err)
				}
			}()
			done = !stopped()
			zen.restart()
			_, trusted, err := zen.Key(them.ID)
			if err != nil {
				t.Fatal(err)
			}
			if told := len(zen.saying(them.ID)) == 2; told == trusted {
				t.Errorf("told of the removal: %t, still trusted: %t", told, trusted)
			}
			got, err := zen.Remove("laptop")
			if err != nil || got.ID != them.ID || len(got.Servers) != 1 {
				t.Errorf("the same command again = %+v, %v", got, err)
			}
			if len(zen.saying(them.ID)) != 2 || len(zen.listed()) != 1 {
				t.Errorf("it said %v and lists %+v", zen.saying(them.ID), zen.listed())
			}
		})
		if done || t.Failed() {
			if n < 8 {
				t.Errorf("only %d steps were tried", n-1)
			}
			return
		}
	}
}
