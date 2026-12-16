package db

import (
	"errors"
	"slices"
	"testing"
	"time"
)

// TestARoundsRowIsReplaced pins a round that is written again: one row, with the new
// values, and the labels of its binding on it.
func TestARoundsRowIsReplaced(t *testing.T) {
	d := openTestDB(t)
	b := newTestBinding("webshop", repoSeenAt)
	b.Feature, b.Ticket, b.Server = "auth", "o/r#607", "zen"
	saveBinding(t, d, b)
	saveRounds(t, d, newTestRound(b.ID, 1, OutcomeOpen))
	saveRounds(t, d, newTestRound(b.ID, 1, OutcomeReported))

	rounds, err := d.Rounds(b.ID)
	if err != nil || len(rounds) != 1 || rounds[0].Outcome != OutcomeReported {
		t.Fatalf("Rounds = %+v, %v, want one reported round", rounds, err)
	}
	if rounds[0].Actor != "builder" {
		t.Errorf("Actor = %q, want builder for a round that names none", rounds[0].Actor)
	}
	rows, err := d.Query(Filter{Binding: "webshop"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("Query = %+v, %v", rows, err)
	}
	if r := rows[0]; r.Ticket == nil || *r.Ticket != "o/r#607" || r.Feature == nil || *r.Feature != "auth" || r.Server == nil || *r.Server != "zen" {
		t.Errorf("labels = %v %v %v, want the binding's", r.Feature, r.Ticket, r.Server)
	}
}

// TestARoundKeepsWhatItsLogDoesNotSay pins the two columns a later computation does not
// clear: when a round began, and whose login it drew from.
func TestARoundKeepsWhatItsLogDoesNotSay(t *testing.T) {
	d := openTestDB(t)
	id := saveBinding(t, d, newTestBinding("webshop", repoSeenAt))
	first := newTestRound(id, 1, OutcomeOpen)
	first.Account = ptr("cp2")
	saveRounds(t, d, first, Round{BindingID: id, Number: 1, Outcome: OutcomeReported})

	got, err := d.Rounds(id)
	if err != nil || len(got) != 1 {
		t.Fatalf("Rounds = %+v, %v", got, err)
	}
	if !got[0].StartedAt.Equal(first.StartedAt) || got[0].Account == nil || *got[0].Account != "cp2" || got[0].Outcome != OutcomeReported {
		t.Errorf("round = %+v, want the time and the account of the first write", got[0])
	}

	before := time.Now().Add(-time.Second)
	saveRounds(t, d, Round{BindingID: id, Number: 2, Outcome: OutcomeOpen})
	if got, err = d.Rounds(id); err != nil || len(got) != 2 || got[1].StartedAt.Before(before) {
		t.Errorf("a round without a time = %+v, %v, want the time its row was made", got, err)
	}
}

func TestARoundThatIsNoneIsRefused(t *testing.T) {
	d := openTestDB(t)
	id := saveBinding(t, d, newTestBinding("webshop", repoSeenAt))
	for what, r := range map[string]Round{
		"an unknown outcome": {Number: 1, Outcome: "won"},
		"no number":          {Outcome: OutcomeOpen},
	} {
		err := d.Tx(func(tx *Tx) error {
			return tx.BindingSave(BindingWrite{Binding: Binding{ID: id}, Rounds: []Round{r}})
		})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", what, err)
		}
	}
	inTx(t, d, func(tx *Tx) error {
		if n, err := tx.RoundNumbers(id); err != nil || len(n) != 0 {
			t.Errorf("rounds = %v, %v, want none", n, err)
		}
		return nil
	})
}

// TestEventsForReadsWhatARoundIsMadeOf pins the narrow read behind a computation: the
// round's own entries, and those of the kinds that count for every round.
func TestEventsForReadsWhatARoundIsMadeOf(t *testing.T) {
	d := openTestDB(t)
	id := saveBinding(t, d, newTestBinding("webshop", repoSeenAt))
	events := make([]Event, 4)
	for i := range events {
		events[i] = testEvent(i + 1)
		events[i].Round = i + 1
	}
	events[0].Kind = "pick"
	saveEvents(t, d, id, events...)

	inTx(t, d, func(tx *Tx) error {
		for _, c := range []struct {
			rounds []int
			kinds  []string
			want   []int
		}{
			{[]int{3}, []string{"pick"}, []int{1, 3}},
			{[]int{2, 4}, nil, []int{2, 4}},
			{nil, []string{"pick"}, []int{1}},
		} {
			got, err := tx.EventsFor(id, c.rounds, c.kinds...)
			if err != nil || !slices.Equal(eventSeqs(got), c.want) {
				t.Errorf("EventsFor(%v, %v) = %v, %v, want %v", c.rounds, c.kinds, eventSeqs(got), err, c.want)
			}
		}
		if n, err := tx.EventMaxSeq(id); err != nil || n != 4 {
			t.Errorf("EventMaxSeq = %d, %v, want 4", n, err)
		}
		if n, err := tx.EventMaxSeq("no-such-binding"); err != nil || n != 0 {
			t.Errorf("EventMaxSeq of no binding = %d, %v, want 0", n, err)
		}
		return nil
	})
}
