package convert

import (
	"cmp"
	"context"
	"slices"
)

// matched is one binding of the new store: what a record and a history said
// about it, or the one of the two that exists.
type matched struct {
	// ID is the record's id, or the history's when there is no record.
	ID string
	// Record is nil for a binding known from the history alone. It is
	// finished, and left the live list at RemovedAt.
	Record    *oldRecord
	History   *oldHistory
	RemovedAt string
	// Events is empty until wholeLogs makes it.
	Events []matchedEvent
	// MissingRounds are the rounds the record's log shows that no round row
	// has: the caller makes them from the log.
	MissingRounds []int
	// HistoryOnly is what the history's row said that the record does not.
	HistoryOnly map[string]any
	// Unclear says why a candidate with the same machine, name and creation
	// time was not taken, for the owner to read. Empty when there was none.
	Unclear string
}

const (
	unclearTie      = "its events fit several bindings equally well"
	unclearNoEvents = "no binding of its name and time shares an event with it"
	unclearOther    = "another binding of this name and time fits better"
)

// none is no index.
const none = -1

// matchBindings makes one binding of a record and its copy in the history, and
// keeps all others apart. They carry no common id, so machine, name and
// creation time say which can belong together, and the events which do. What
// stays unclear is two bindings rather than one wrong one.
func matchBindings(old oldBindings) ([]matched, error) {
	pairs, unclearRecords, unclearHistories := pairBindings(old)
	var out []matched
	taken := map[int]bool{}
	for i := range old.Records {
		rec := &old.Records[i]
		m := matched{ID: rec.ID, Record: rec, Unclear: unclearRecords[i]}
		var rounds []int
		if j, ok := pairs[i]; ok {
			taken[j] = true
			m.History = &old.Histories[j]
			rounds = m.History.Rounds
			var err error
			if m.HistoryOnly, err = historyOnly(m.History.Row, rec.Row); err != nil {
				return nil, err
			}
		}
		m.MissingRounds = missingRounds(rec.Events, rounds)
		out = append(out, m)
	}
	for j := range old.Histories {
		if taken[j] {
			continue
		}
		h := &old.Histories[j]
		out = append(out, matched{ID: h.ID, History: h, RemovedAt: removedAt(h), Unclear: unclearHistories[j]})
	}
	return out, nil
}

// wholeLogs is m with all its logs say, and one log made of them. m itself stays
// without them, so what is returned is all that holds them.
func (m matched) wholeLogs(ctx context.Context) (matched, error) {
	var live, copied []oldEvent
	var err error
	if m.Record != nil {
		record := *m.Record
		if record.Events, err = wholeEvents(ctx, record.Events); err != nil {
			return matched{}, err
		}
		m.Record, live = &record, record.Events
	}
	if m.History != nil {
		history := *m.History
		if history.Events, err = wholeEvents(ctx, history.Events); err != nil {
			return matched{}, err
		}
		m.History, copied = &history, history.Events
	}
	m.Events = matchEvents(live, copied)
	return m, nil
}

// pairBindings returns the history index of each record that has one. A record
// and a history are paired only when each is the other's one best fit.
func pairBindings(old oldBindings) (pairs map[int]int, records, histories map[int]string) {
	type key struct{ machine, name, created string }
	groups := map[key][2][]int{}
	for i, rec := range old.Records {
		k := key{rec.Machine, rec.Name, instant(rec.CreatedAt)}
		g := groups[k]
		g[0] = append(g[0], i)
		groups[k] = g
	}
	for j, h := range old.Histories {
		k := key{h.Machine, h.Name, instant(h.CreatedAt)}
		g := groups[k]
		g[1] = append(g[1], j)
		groups[k] = g
	}
	pairs, records, histories = map[int]int{}, map[int]string{}, map[int]string{}
	for _, g := range groups {
		if len(g[0]) == 0 || len(g[1]) == 0 {
			continue
		}
		score := func(i, j int) fit { return fitOf(old.Records[i].Events, old.Histories[j].Events) }
		forHistory := map[int]int{}
		for _, j := range g[1] {
			i, why := bestFit(g[0], func(i int) fit { return score(i, j) })
			if forHistory[j] = i; why != "" {
				forHistory[j], histories[j] = none, why
			}
		}
		for _, i := range g[0] {
			j, why := bestFit(g[1], func(j int) fit { return score(i, j) })
			if why == "" && forHistory[j] == i {
				pairs[i] = j
				delete(forHistory, j)
				continue
			}
			records[i] = cmp.Or(why, histories[j], unclearOther)
		}
		for j, i := range forHistory {
			if i != none {
				histories[j] = unclearOther
			}
		}
	}
	return pairs, records, histories
}

// fit is how well a record and a history go together: how many events they
// share, and whether they could have shared any.
type fit struct {
	shared     int
	bothLogged bool
}

func fitOf(live, history []oldEvent) fit {
	count := map[eventKey]int{}
	for _, e := range live {
		count[keyOf(e)]++
	}
	f := fit{bothLogged: len(live) > 0 && len(history) > 0}
	for _, e := range history {
		if count[keyOf(e)] > 0 {
			count[keyOf(e)]--
			f.shared++
		}
	}
	return f
}

// bestFit picks the candidate that shares the most events; equally many are a
// tie. A lone one is picked on machine, name and creation time alone while one
// of the two logs is empty. With two logs that share nothing, only a guess
// would make them one binding.
func bestFit(candidates []int, of func(int) fit) (best int, why string) {
	var top fit
	ties := 0
	for _, c := range candidates {
		switch f := of(c); {
		case ties == 0 || f.shared > top.shared:
			best, top, ties = c, f, 1
		case f.shared == top.shared:
			ties++
		}
	}
	switch {
	case top.shared == 0 && (ties > 1 || top.bothLogged):
		return none, unclearNoEvents
	case ties > 1:
		return none, unclearTie
	}
	return best, ""
}

// missingRounds lists the rounds a log shows that have no row, in order. An
// entry of round 0 belongs to no round.
func missingRounds(log []oldEvent, have []int) []int {
	var missing []int
	for _, e := range log {
		if e.Round > 0 && !slices.Contains(have, e.Round) && !slices.Contains(missing, e.Round) {
			missing = append(missing, e.Round)
		}
	}
	slices.Sort(missing)
	return missing
}

// removedAt is when a binding with no record left the live list: its archive
// time, else its last event's, else its own creation when it never had one.
func removedAt(h *oldHistory) string {
	c := cellReader{row: h.Row}
	if at := c.optional("archived_at"); at != "" {
		return at
	}
	last := ""
	for _, e := range h.Events {
		last = laterOf(last, e.TS)
	}
	return cmp.Or(last, h.CreatedAt)
}
