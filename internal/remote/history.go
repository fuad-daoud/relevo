package remote

import (
	"cmp"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// HistoryPath lists the rounds from before a server's data was converted, and is what the
// path of each of them begins with. The key of such a round's client does not say which
// machine sent it, so any client may collect it.
const HistoryPath = "/v1/history"

// HistoryRoundPath is the path of one part of such a round. binding is the server's record id.
func HistoryRoundPath(binding string, round int, part string) string {
	return fmt.Sprintf("%s/%s/%d/%s", HistoryPath, url.PathEscape(binding), round, part)
}

// AllHistory asks for page after page, each after the last round of the one before, and
// returns their rounds with the oldest first.
func AllHistory(page func(after UnconfirmedRound) ([]UnconfirmedRound, error)) ([]UnconfirmedRound, error) {
	var all []UnconfirmedRound
	var last UnconfirmedRound
	for {
		next, err := page(last)
		if err != nil {
			return nil, err
		}
		if len(next) == 0 {
			break
		}
		end := next[len(next)-1]
		if cmp.Or(strings.Compare(end.Binding, last.Binding), end.Round-last.Round) <= 0 {
			return nil, fmt.Errorf("the list of old rounds goes back from %s/%d to %s/%d", last.Binding, last.Round, end.Binding, end.Round)
		}
		all, last = append(all, next...), end
	}
	slices.SortStableFunc(all, func(a, b UnconfirmedRound) int { return a.ClosedAt.Compare(b.ClosedAt) })
	return all, nil
}
