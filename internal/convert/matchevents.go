package convert

import (
	"slices"
	"strings"
	"time"
)

// matchedEvent is one entry of a binding's log, with what each side said of it.
type matchedEvent struct {
	// Seq is the live entry's own number. Entries only the history has are
	// numbered on from the last one.
	Seq int
	// Live stands when there are both. It is nil for an entry only the history
	// has, and History for one only the live log has.
	Live, History *oldEvent
	// OldEntry is the history's whole JSON where it says something else.
	OldEntry string
}

// eventKey is what tells two entries of one binding apart. It is not unique:
// several entries can be written in one millisecond.
type eventKey struct {
	round               int
	at, kind, direction string
}

// The direction's old name. v0.27.3 reads it as the new one, so a copy made
// after the rename carries another word than the entry it was made from.
const (
	toBuilder = "to_builder"
	toRunner  = "to_runner"
)

func keyOf(e oldEvent) eventKey {
	direction := e.Direction
	if direction == toBuilder {
		direction = toRunner
	}
	return eventKey{round: e.Round, at: instant(e.TS), kind: e.Kind, direction: direction}
}

// matchEvents makes one log of a record's and its copy's, both in order.
//
// The copy counts from 0 and the record from 1, so an entry is first looked
// for one number up. Entries that moved, because one side lost or repeated
// one, are then paired by what they are: equal JSON first, then in order.
func matchEvents(live, history []oldEvent) []matchedEvent {
	out := make([]matchedEvent, len(live))
	bySeq := map[int]int{}
	for i := range live {
		out[i] = matchedEvent{Seq: live[i].Seq, Live: &live[i]}
		bySeq[live[i].Seq] = i
	}
	left := map[eventKey][]int{}
	for j := range history {
		k := keyOf(history[j])
		if i, ok := bySeq[history[j].Seq+1]; ok && keyOf(live[i]) == k && out[i].History == nil {
			out[i].History = &history[j]
			continue
		}
		left[k] = append(left[k], j)
	}
	free := map[eventKey][]int{}
	for i := range live {
		if out[i].History == nil {
			k := keyOf(live[i])
			free[k] = append(free[k], i)
		}
	}
	var alone []int
	for k, js := range left {
		js = pairLeft(out, history, free[k], js)
		alone = append(alone, js...)
	}
	for i := range out {
		if h := out[i].History; h != nil && !sameJSON(out[i].Live.Entry, h.Entry) {
			out[i].OldEntry = h.Entry
		}
	}
	return append(out, historyAlone(live, history, alone)...)
}

// pairLeft pairs the entries of one key that the numbers did not, and returns
// the history entries with nothing left to pair with.
func pairLeft(out []matchedEvent, history []oldEvent, free, left []int) []int {
	take := func(fits func(live, old oldEvent) bool) {
		left = slices.DeleteFunc(left, func(j int) bool {
			at := slices.IndexFunc(free, func(i int) bool { return fits(*out[i].Live, history[j]) })
			if at < 0 {
				return false
			}
			out[free[at]].History = &history[j]
			free = slices.Delete(free, at, at+1)
			return true
		})
	}
	take(func(live, old oldEvent) bool { return sameJSON(live.Entry, old.Entry) })
	take(func(oldEvent, oldEvent) bool { return true })
	return left
}

// historyAlone numbers the entries only the history has, in time order, after
// the live log's last number. Their own numbers are taken by other entries.
func historyAlone(live, history []oldEvent, alone []int) []matchedEvent {
	slices.SortFunc(alone, func(a, b int) int {
		x, errX := time.Parse(time.RFC3339Nano, history[a].TS)
		y, errY := time.Parse(time.RFC3339Nano, history[b].TS)
		switch {
		case errX != nil && errY != nil:
			if c := strings.Compare(history[a].TS, history[b].TS); c != 0 {
				return c
			}
		case errX != nil:
			return 1
		case errY != nil:
			return -1
		default:
			if c := x.Compare(y); c != 0 {
				return c
			}
		}
		return a - b
	})
	last := 0
	for _, e := range live {
		last = max(last, e.Seq)
	}
	out := make([]matchedEvent, 0, len(alone))
	for n, j := range alone {
		out = append(out, matchedEvent{Seq: last + 1 + n, History: &history[j]})
	}
	return out
}
