package db

import (
	"errors"
	"slices"
	"testing"
	"time"
)

// confirmRound confirms one round for the one machine there is.
func confirmRound(t *testing.T, d *DB, id string, n int) {
	t.Helper()
	inTx(t, d, func(tx *Tx) error { return tx.ServedConfirm(id, n, "hash", repoSeenAt) })
}

func execSQL(t *testing.T, d *DB, stmt string, args ...any) {
	t.Helper()
	inTx(t, d, func(tx *Tx) error { _, err := tx.exec(stmt, args...); return err })
}

// TestServedRoundsAreHeldAndConfirmedOneByOne pins the numbers a server's binding
// carries: every round up to the newest closed one is waited for, a save that says
// nothing of them takes none away, and the confirmed one is that up to which none is
// missing.
func TestServedRoundsAreHeldAndConfirmedOneByOne(t *testing.T) {
	d := openTestDB(t)
	b := newTestBinding("api", repoSeenAt)
	b.Owner = "c1"
	id := saveBinding(t, d, b)
	// Round 1 ran, and its close could not be recorded.
	saveRounds(t, d, newTestRound(id, 1, OutcomeReported))
	for _, closed := range []int{0, 2, 3, 0} {
		b.Round, b.ServedClosed = 4, closed
		saveBinding(t, d, b)
	}
	want := func(confirmed int) {
		t.Helper()
		got := liveBinding(t, d, "c1", "api")
		rev, _, err := d.BindingRevision("c1", "api")
		if err != nil || got.ServedClosed != 3 || got.ServedConfirmed != confirmed || rev.ServedClosed != 3 || rev.ServedConfirmed != confirmed {
			t.Errorf("closed %d, confirmed %d, revision %+v, %v, want 3 and %d", got.ServedClosed, got.ServedConfirmed, rev, err, confirmed)
		}
	}
	want(0)
	confirmRound(t, d, id, 1)
	want(1)
	confirmRound(t, d, id, 3)
	want(1) // round 2 is still missing
	confirmRound(t, d, id, 2)
	want(3)
}

// TestAChangeTakesTheConfirmationBack pins that a confirmation is of the round as it
// was: a later entry, file or row of that round makes the server wait again, while a
// save that brings the same again, a delivery and another round's change do not.
func TestAChangeTakesTheConfirmationBack(t *testing.T) {
	report := RoundFile{Name: "001-report.md", Round: 1, Hash: aHash("a"), Bytes: 1, MTime: repoSeenAt}
	row := newTestRound("", 1, OutcomeReported)
	for what, tc := range map[string]struct {
		write BindingWrite
		gone  bool
	}{
		"the same again":          {BindingWrite{Files: []RoundFile{report}, Rounds: []Round{row}}, false},
		"another round's file":    {BindingWrite{Files: []RoundFile{{Name: "002-x", Round: 2, Hash: aHash("b")}}}, false},
		"an entry":                {BindingWrite{Events: []Event{testEvent(2)}}, true},
		"an entry of no round":    {BindingWrite{Events: []Event{{Seq: 2, TS: repoSeenAt, Entry: "{}"}}}, true},
		"a file":                  {BindingWrite{Files: []RoundFile{{Name: "001-late.log", Round: 1, Hash: aHash("b")}}}, true},
		"other contents":          {BindingWrite{Files: []RoundFile{{Name: "001-report.md", Round: 1, Hash: aHash("c")}}}, true},
		"a file that was touched": {BindingWrite{Files: []RoundFile{{Name: "001-report.md", Round: 1, Hash: aHash("a"), Bytes: 1, MTime: repoSeenAt.Add(1)}}}, true},
		"another outcome":         {BindingWrite{Rounds: []Round{newTestRound("", 1, OutcomeHalted)}}, true},
	} {
		t.Run(what, func(t *testing.T) {
			d := openTestDB(t)
			b := newTestBinding("api", repoSeenAt)
			b.Owner, b.Round, b.ServedClosed = "c1", 2, 1
			id := saveBinding(t, d, b)
			inTx(t, d, func(tx *Tx) error {
				return tx.BindingSave(BindingWrite{Binding: Binding{ID: id}, Files: []RoundFile{report}, Rounds: []Round{row}, Events: []Event{testEvent(1)}})
			})
			confirmRound(t, d, id, 1)
			inTx(t, d, func(tx *Tx) error { return tx.EventConfirm(id, 1, repoSeenAt, "ack") })
			tc.write.Binding.ID = id
			inTx(t, d, func(tx *Tx) error { return tx.BindingSave(tc.write) })
			rounds, err := d.ServedRounds(id)
			if err != nil || len(rounds) != 1 {
				t.Fatalf("ServedRounds = %+v, %v, want one", rounds, err)
			}
			if gone := rounds[0].ConfirmedAt == nil; gone != tc.gone || (rounds[0].Manifest == "") != tc.gone {
				t.Errorf("confirmation after %s: %+v, want gone = %v", what, rounds[0], tc.gone)
			}
		})
	}
}

// TestABindingThatEndsIsHeldWhole pins that a round which never closed is waited for
// too once nothing can close it any more, and does not count as closed.
func TestABindingThatEndsIsHeldWhole(t *testing.T) {
	for _, end := range []string{"done", "removed"} {
		t.Run(end, func(t *testing.T) {
			d := openTestDB(t)
			b := newTestBinding("api", repoSeenAt)
			b.Owner, b.Round, b.ServedClosed = "c1", 2, 1
			id := saveBinding(t, d, b)
			putRow(t, d, id, RoundFile{Name: "002-prompt.md", Round: 2, Hash: aHash("a"), Bytes: 5, MTime: repoSeenAt})
			if rounds, _ := d.ServedRounds(id); len(rounds) != 1 {
				t.Fatalf("a live binding is held for %d rounds, want the closed one", len(rounds))
			}
			if end == "done" {
				b.State = "done"
				saveBinding(t, d, b)
				if got := liveBinding(t, d, "c1", "api"); got.ServedClosed != 1 {
					t.Errorf("newest closed round = %d, want 1: round 2 never closed", got.ServedClosed)
				}
			} else {
				inTx(t, d, func(tx *Tx) error { return tx.BindingRemove(id, time.Now()) })
			}
			waiting, err := d.WaitingRounds("c1")
			if err != nil || len(waiting) != 2 || waiting[1].Number != 2 || waiting[1].Bytes != 5 || waiting[1].Removed != (end == "removed") {
				t.Errorf("WaitingRounds = %+v, %v, want rounds 1 and 2", waiting, err)
			}
		})
	}
	d := openTestDB(t)
	own := saveBinding(t, d, newTestBinding("mine", repoSeenAt))
	saveRounds(t, d, newTestRound(own, 1, OutcomeReported))
	inTx(t, d, func(tx *Tx) error { return tx.BindingRemove(own, repoSeenAt) })
	if rounds, _ := d.ServedRounds(own); len(rounds) != 0 {
		t.Errorf("a machine waits for a confirmation of its own binding: %+v", rounds)
	}
}

// TestWaitingRoundsAreTheOwnersOldestFirst pins whose rounds a client is told of and in
// which order.
func TestWaitingRoundsAreTheOwnersOldestFirst(t *testing.T) {
	d := openTestDB(t)
	// They close in another order than they were made in, and than their ids have.
	for _, made := range []struct {
		name   string
		closed time.Duration
	}{{"c", time.Hour}, {"a", 2 * time.Hour}, {"b", 0}, {"d", 0}} {
		name := made.name
		b := newTestBinding(name, repoSeenAt)
		b.Owner, b.Round, b.ServedClosed, b.UpdatedAt = "c1", 2, 1, repoSeenAt.Add(made.closed)
		b.LinkMachine, b.LinkID = "m1", "link-"+name
		if name == "b" {
			b.Owner = "c2"
		}
		saveBinding(t, d, b)
	}
	waiting, err := d.WaitingRounds("c1")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range waiting {
		got = append(got, w.Name+" "+w.LinkMachine+" "+w.LinkID)
	}
	if want := []string{"d m1 link-d", "c m1 link-c", "a m1 link-a"}; !slices.Equal(got, want) {
		t.Errorf("waiting = %q, want %q", got, want)
	}
}

// TestAConfirmationKeepsTheMarkOfOldHistory pins what a confirmation writes, and what is none
// at all.
func TestAConfirmationKeepsTheMarkOfOldHistory(t *testing.T) {
	d := openTestDB(t)
	b := newTestBinding("api", repoSeenAt)
	b.Owner, b.Round, b.ServedClosed = "c1", 2, 1
	id := saveBinding(t, d, b)
	if _, err := d.sqlDB.Exec(`UPDATE served_round SET needs = ?`, HistoryNeeds); err != nil {
		t.Fatal(err)
	}
	confirm := func(n int, hash string) error {
		return d.Tx(func(tx *Tx) error { return tx.ServedConfirm(id, n, hash, repoSeenAt) })
	}
	for what, err := range map[string]error{"no manifest": confirm(1, ""), "no such round": confirm(9, "h")} {
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("confirm with %s = %v, want a refusal", what, err)
		}
	}
	if r, _ := d.ServedRounds(id); r[0].ConfirmedAt != nil {
		t.Errorf("a refused confirmation left %+v", r[0])
	}
	if err := confirm(1, "h"); err != nil {
		t.Fatal(err)
	}
	if r, _ := d.ServedRounds(id); r[0].ConfirmedAt == nil || r[0].Manifest != "h" || r[0].Needs != HistoryNeeds {
		t.Errorf("confirmed: %+v, want the hash, a time and the mark", r[0])
	}
	inTx(t, d, func(tx *Tx) error { return tx.ServedUnconfirm(id, 1) })
	if r, _ := d.ServedRounds(id); r[0].ConfirmedAt != nil || r[0].Needs != HistoryNeeds {
		t.Errorf("taken back: %+v, want it unconfirmed and still marked", r[0])
	}
}
