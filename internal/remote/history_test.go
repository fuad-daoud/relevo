package remote

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// TestAllHistoryAsksUntilNothingFollows pins that each page is asked for after the last round of
// the one before, and that the rounds come back in the order they closed.
func TestAllHistoryAsksUntilNothingFollows(t *testing.T) {
	t.Parallel()
	closed := func(binding string, round int, day int) UnconfirmedRound {
		return UnconfirmedRound{Binding: binding, Round: round, ClosedAt: time.Date(2026, 10, day, 0, 0, 0, 0, time.UTC)}
	}
	pages := [][]UnconfirmedRound{{closed("01A", 1, 3), closed("01A", 2, 5)}, {closed("01A", 10, 6), closed("01B", 1, 1)}, nil}
	var asked []string
	all, err := AllHistory(func(after UnconfirmedRound) ([]UnconfirmedRound, error) {
		asked = append(asked, fmt.Sprintf("%s/%d", after.Binding, after.Round))
		return pages[len(asked)-1], nil
	})
	if err != nil || !slices.Equal(asked, []string{"/0", "01A/2", "01B/1"}) {
		t.Errorf("asked after %q, %v", asked, err)
	}
	var got []string
	for _, r := range all {
		got = append(got, fmt.Sprintf("%s/%d", r.Binding, r.Round))
	}
	if want := []string{"01B/1", "01A/1", "01A/2", "01A/10"}; !slices.Equal(got, want) {
		t.Errorf("the rounds are %q, want %q", got, want)
	}
}

// TestAllHistoryEndsWithAServerThatRepeatsItself pins that no answer keeps the caller asking
// for ever, and that a page that fails fails all.
func TestAllHistoryEndsWithAServerThatRepeatsItself(t *testing.T) {
	t.Parallel()
	for name, second := range map[string]UnconfirmedRound{
		"the same":           {Binding: "01B", Round: 2},
		"an earlier round":   {Binding: "01B", Round: 1},
		"an earlier binding": {Binding: "01A", Round: 9},
	} {
		asked := 0
		_, err := AllHistory(func(UnconfirmedRound) ([]UnconfirmedRound, error) {
			if asked++; asked == 1 {
				return []UnconfirmedRound{{Binding: "01B", Round: 2}}, nil
			}
			return []UnconfirmedRound{second}, nil
		})
		if err == nil || asked != 2 {
			t.Errorf("%s: asked %d times, %v, want an error after two", name, asked, err)
		}
	}
	broken := errors.New("broken")
	if all, err := AllHistory(func(UnconfirmedRound) ([]UnconfirmedRound, error) { return nil, broken }); !errors.Is(err, broken) || all != nil {
		t.Errorf("a page that fails gives %+v, %v", all, err)
	}
}

func TestHistoryRoundPathKeepsAnIDInItsPlace(t *testing.T) {
	t.Parallel()
	for id, want := range map[string]string{
		"01A": "/v1/history/01A/3/manifest", "../x": "/v1/history/..%2Fx/3/manifest",
	} {
		if got := HistoryRoundPath(id, 3, "manifest"); got != want {
			t.Errorf("the path for %q is %s, want %s", id, got, want)
		}
	}
}
