package convert

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// ev is one entry. ts counts seconds, and two entries of one key are told
// apart by what their JSON says.
func ev(seq, round int, kind string, sec int, says string) oldEvent {
	return oldEvent{Seq: seq, Round: round, Kind: kind, Direction: toRunner, Entry: says,
		TS: time.Date(2026, 10, 1, 9, 0, sec, 0, time.UTC).Format("2006-01-02T15:04:05.000Z")}
}

// pairText shows a merged log as "seq:live-history", with what the history said
// where that was kept.
func pairText(events []matchedEvent) string {
	var out []string
	for _, e := range events {
		live, history := "_", "_"
		if e.Live != nil {
			live = fmt.Sprint(e.Live.Seq)
		}
		if e.History != nil {
			history = fmt.Sprint(e.History.Seq)
		}
		text := fmt.Sprintf("%d:%s-%s", e.Seq, live, history)
		if e.OldEntry != "" {
			text += " " + e.OldEntry
		}
		out = append(out, text)
	}
	return strings.Join(out, ", ")
}

func TestMatchEvents(t *testing.T) {
	for _, tc := range []struct {
		name          string
		live, history []oldEvent
		want          string
	}{
		{"the copy counts from 0",
			[]oldEvent{ev(1, 1, "prompt", 0, `1`), ev(2, 1, "report", 1, `2`)},
			[]oldEvent{ev(0, 1, "prompt", 0, `1`), ev(1, 1, "report", 1, `2`)},
			"1:1-0, 2:2-1"},
		{"a copy that counts as the record does",
			[]oldEvent{ev(1, 1, "prompt", 0, `1`), ev(2, 1, "report", 1, `2`)},
			[]oldEvent{ev(1, 1, "prompt", 0, `1`), ev(2, 1, "report", 1, `2`)},
			"1:1-1, 2:2-2"},
		{"an entry the copy never got moves all after it",
			[]oldEvent{ev(1, 1, "prompt", 0, `1`), ev(2, 1, "pick", 1, `2`), ev(3, 1, "report", 2, `3`)},
			[]oldEvent{ev(0, 1, "prompt", 0, `1`), ev(1, 1, "report", 2, `3`)},
			"1:1-0, 2:2-_, 3:3-1"},
		{"the number agrees but the entry does not",
			[]oldEvent{ev(1, 1, "prompt", 0, `1`)},
			[]oldEvent{ev(0, 2, "prompt", 0, `1`)},
			"1:1-_, 2:_-0"},
		{"repeated entries in one instant pair one to one",
			[]oldEvent{ev(1, 1, "note", 0, `1`), ev(2, 1, "note", 0, `1`), ev(3, 1, "note", 0, `1`)},
			[]oldEvent{ev(7, 1, "note", 0, `1`), ev(8, 1, "note", 0, `1`)},
			"1:1-7, 2:2-8, 3:3-_"},
		{"more repeats in the copy than in the record",
			[]oldEvent{ev(1, 1, "note", 0, `1`)},
			[]oldEvent{ev(5, 1, "note", 0, `1`), ev(6, 1, "note", 0, `1`)},
			"1:1-5, 2:_-6"},
		{"of one key, those that say the same go together first",
			[]oldEvent{ev(1, 1, "note", 0, `"a"`), ev(2, 1, "note", 0, `"b"`)},
			[]oldEvent{ev(5, 1, "note", 0, `"b"`), ev(6, 1, "note", 0, `"c"`)},
			`1:1-6 "c", 2:2-5`},
		{"the number outweighs what the entries say",
			[]oldEvent{ev(1, 1, "note", 0, `"a"`), ev(2, 1, "note", 0, `"b"`)},
			[]oldEvent{ev(0, 1, "note", 0, `"b"`), ev(1, 1, "note", 0, `"a"`)},
			`1:1-0 "b", 2:2-1 "a"`},
		{"decimals written in two ways are no difference",
			[]oldEvent{ev(1, 1, "report", 0, `{"cost":0.0000001}`), ev(2, 1, "report", 1, `{"cost":0.1}`)},
			[]oldEvent{ev(0, 1, "report", 0, `{"cost":1e-07}`), ev(1, 1, "report", 1, `{"cost":0.2}`)},
			`1:1-0, 2:2-1 {"cost":0.2}`},
		{"entries only the copy has follow in time order",
			[]oldEvent{ev(4, 1, "prompt", 9, `1`)},
			[]oldEvent{ev(0, 1, "late", 5, `1`), ev(1, 1, "early", 2, `1`), ev(2, 1, "tie", 5, `1`)},
			"4:4-_, 5:_-1, 6:_-0, 7:_-2"},
		{"no live log",
			nil, []oldEvent{ev(0, 1, "prompt", 0, `1`), ev(1, 1, "report", 1, `2`)},
			"1:_-0, 2:_-1"},
		{"no copy", []oldEvent{ev(1, 1, "prompt", 0, `1`)}, nil, "1:1-_"},
	} {
		if got := pairText(matchEvents(tc.live, tc.history)); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
}

// Every part of the key counts, and a round number one off is another round.
func TestKeyOfEvent(t *testing.T) {
	base := ev(1, 2, "prompt", 0, `1`)
	for name, change := range map[string]func(*oldEvent){
		"round":     func(e *oldEvent) { e.Round-- },
		"time":      func(e *oldEvent) { e.TS = "2026-10-01T09:00:00.001Z" },
		"kind":      func(e *oldEvent) { e.Kind = "note" },
		"direction": func(e *oldEvent) { e.Direction = "to_planner" },
	} {
		other := base
		change(&other)
		if keyOf(other) == keyOf(base) {
			t.Errorf("another %s is the same entry", name)
		}
	}
	renamed := base
	renamed.Direction, renamed.Seq, renamed.Entry = toBuilder, 9, `2`
	if keyOf(renamed) != keyOf(base) {
		t.Error("the direction's old name makes another entry")
	}
}

// An entry whose time cannot be read still gets a place of its own, after the
// others, and the same one each run.
func TestHistoryAloneOrdersTimesThatAreNone(t *testing.T) {
	bad := func(seq int, ts string) oldEvent {
		e := ev(seq, 1, "x", 0, `1`)
		e.TS = ts
		return e
	}
	history := []oldEvent{bad(0, "soon"), bad(1, "later"), ev(2, 1, "x", 5, `1`), bad(3, "soon"), ev(4, 1, "x", 1, `1`)}
	for range 20 {
		if got := pairText(matchEvents(nil, history)); got != "1:_-4, 2:_-2, 3:_-1, 4:_-0, 5:_-3" {
			t.Fatal(got)
		}
	}
}

// However the two logs differ, each entry of either is in the result once.
func TestMatchEventsLosesNothing(t *testing.T) {
	var live, history []oldEvent
	for i := range 60 {
		e := ev(i+1, i%3, []string{"a", "b"}[i%2], i/7, fmt.Sprint(i%5))
		if i%4 != 0 {
			live = append(live, e)
		}
		if i%5 != 0 {
			e.Seq = i
			history = append(history, e)
		}
	}
	var liveSeqs, historySeqs, seqs []int
	for _, e := range matchEvents(live, history) {
		seqs = append(seqs, e.Seq)
		if e.Live != nil {
			liveSeqs = append(liveSeqs, e.Live.Seq)
			if e.Seq != e.Live.Seq {
				t.Errorf("entry %d was numbered %d", e.Live.Seq, e.Seq)
			}
		}
		if e.History != nil {
			historySeqs = append(historySeqs, e.History.Seq)
		}
		if e.Live != nil && e.History != nil && keyOf(*e.Live) != keyOf(*e.History) {
			t.Errorf("%d and %d are not one entry", e.Live.Seq, e.History.Seq)
		}
	}
	numbers := func(events []oldEvent) []int {
		var out []int
		for _, e := range events {
			out = append(out, e.Seq)
		}
		return out
	}
	slices.Sort(historySeqs)
	if !slices.Equal(liveSeqs, numbers(live)) || !slices.Equal(historySeqs, numbers(history)) {
		t.Errorf("live %v, history %v", liveSeqs, historySeqs)
	}
	if slices.Sort(seqs); len(slices.Compact(seqs)) != len(liveSeqs)+len(historySeqs)-countPairs(live, history) {
		t.Errorf("numbers are not unique: %v", seqs)
	}
}

func countPairs(live, history []oldEvent) int {
	pairs := 0
	for _, e := range matchEvents(live, history) {
		if e.Live != nil && e.History != nil {
			pairs++
		}
	}
	return pairs
}
