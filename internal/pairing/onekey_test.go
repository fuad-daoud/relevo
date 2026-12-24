package pairing

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/machinesync"
)

// ways are the ways a machine gets another key: the two commands, and a join of a machine that
// has the same one.
var ways = map[string]func(h *home) error{
	"config secret set": func(h *home) error {
		made, err := keys.Generate()
		if err != nil {
			return err
		}
		raw, err := keys.MarshalPrivate(made)
		if err != nil {
			return err
		}
		return h.config.PutSecret(db.ClientKey, raw)
	},
	"config secret rm": func(h *home) error { return h.config.SecretDelete(db.ClientKey) },
	"a pairing":        func(h *home) error { return h.Rekey(h.self().Key.Public) },
}

// works has a machine write a binding with one round that is over, which is when others are told
// of it.
func (h *home) works(id string) {
	h.t.Helper()
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := h.db.Tx(func(t *db.Tx) error {
		return t.BindingSave(db.BindingWrite{
			Binding: db.Binding{ID: id, Name: id, State: "done", Round: 1, Doc: "{}", CreatedAt: now},
			Rounds:  []db.Round{{Number: 1, StartedAt: now, ClosedAt: &now, Outcome: db.OutcomeReported}},
			Events: []db.Event{{Seq: 1, TS: now, Round: 1, Direction: "to_runner", Kind: "prompt",
				Entry: fmt.Sprintf(`{"ts":%q,"round":1,"direction":"to_runner","kind":"prompt"}`, now.Format(time.RFC3339Nano))}},
		})
	}); err != nil {
		h.t.Fatal(err)
	}
}

// gets has h receive all that another machine has, as an exchange would give it.
func (h *home) gets(from *home) {
	h.t.Helper()
	shared := h.db.SharedOnly()
	files, err := filestore.Open(h.t.TempDir())
	if err != nil {
		h.t.Fatal(err)
	}
	heads, err := changes.Heads(from.db)
	if err != nil {
		h.t.Fatal(err)
	}
	d := machinesync.Deps{DB: shared, Peers: h.db, Peer: from.self().ID, Files: files, Config: config.Open(shared), Now: time.Now}
	if stopped, _, err := machinesync.Compare(d, heads, from.db.EntryHash); err != nil || len(stopped) > 0 {
		h.t.Fatalf("Compare = %v, %v", stopped, err)
	}
	// Its own list says up to where those of others are taken.
	own := slices.IndexFunc(heads, func(l changes.Head) bool { return l.Machine == from.self().ID })
	heads[0], heads[own] = heads[own], heads[0]
	for _, head := range heads {
		all, err := changes.Read(from.db, head.List, 0, 1<<30)
		if err != nil {
			h.t.Fatal(err)
		}
		for _, e := range all {
			if out, err := machinesync.Receive(d, e); err != nil || out.State != machinesync.Applied && out.State != machinesync.Had {
				h.t.Fatalf("entry %d, %s %s = %+v, %v", e.Number, e.Kind, e.Key, out, err)
			}
		}
	}
	if err := machinesync.Settle(d); err != nil {
		h.t.Fatal(err)
	}
}

// TestAPeerGetsAllThatWasWrittenUnderTheKeyBefore gives a machine with work and settings of its
// own another key, in each way there is and ended at each step of it. It then works on, pairs, and
// the other machine gets everything it ever wrote under the one key it was told.
func TestAPeerGetsAllThatWasWrittenUnderTheKeyBefore(t *testing.T) {
	for name, replace := range ways {
		t.Run(name, func(t *testing.T) {
			for n := int32(1); ; n++ {
				done := false
				t.Run(strconv.Itoa(int(n)), func(t *testing.T) {
					zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
					zen.giveServers("contabo")
					zen.works("before")
					was := zen.self().Key
					stopped := stopAt(t, n)
					func() {
						defer func() {
							if r := recover(); r != nil && r != "stopped" {
								panic(r)
							}
						}()
						if err := replace(zen); err != nil {
							t.Error(err)
						}
					}()
					if done = !stopped(); done {
						if zen.self().Key.Public.Equal(was.Public) {
							t.Error("it has the key it had")
						}
						zen.verifies() // there is nothing left for whoever comes next
					}
					zen.restart()
					if n%2 == 0 {
						zen.works("after") // and otherwise the pairing is the first to find it
					}
					pair(t, zen, laptop)
					zen.trusts(laptop, false)
					laptop.trusts(zen, true)
					laptop.gets(zen)
					zen.gets(laptop)
					if a, b := dbtest.SharedRows(t, zen.db), dbtest.SharedRows(t, laptop.db); !slices.Equal(a, b) {
						t.Errorf("the rows differ:\n%q\n%q", a, b)
					}
				})
				if done || t.Failed() {
					if n < 6 {
						t.Errorf("only %d steps were tried", n-1)
					}
					return
				}
			}
		})
	}
}

// TestAPairedMachineKeepsItsKey asks for another key in each way there is, on both sides of a
// pairing and after the other machine was removed. Each is refused and changes nothing.
func TestAPairedMachineKeepsItsKey(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	pair(t, zen, laptop)
	refuses := func(h *home) {
		t.Helper()
		was, rows := h.self().Key, dbtest.SharedRows(t, h.db)
		heads, err := changes.Heads(h.db)
		if err != nil {
			t.Fatal(err)
		}
		revisions, err := h.db.Revisions(1000)
		if err != nil {
			t.Fatal(err)
		}
		for name, replace := range ways {
			if err := replace(h); !errors.Is(err, db.ErrPairedBefore) {
				t.Errorf("%s on %s = %v, want ErrPairedBefore", name, h.self().Name, err)
			}
		}
		after, err := changes.Heads(h.db)
		if err != nil || !slices.Equal(after, heads) || !slices.Equal(dbtest.SharedRows(t, h.db), rows) || !h.self().Key.Public.Equal(was.Public) {
			t.Errorf("a refused key changed something on %s: %+v, %v", h.self().Name, after, err)
		}
		if now, err := h.db.Revisions(1000); err != nil || len(now) != len(revisions) {
			t.Errorf("a refused key is in the history: %d and then %d lines, %v", len(revisions), len(now), err)
		}
	}
	refuses(zen)
	refuses(laptop)
	if _, err := zen.Remove("laptop"); err != nil {
		t.Fatal(err)
	}
	refuses(zen)
	// The key it has can be stored again, as from a backup of it.
	raw, err := keys.MarshalPrivate(zen.self().Key)
	if err != nil {
		t.Fatal(err)
	}
	if err := zen.config.PutSecret(db.ClientKey, raw); err != nil {
		t.Errorf("the same key = %v", err)
	}
}
