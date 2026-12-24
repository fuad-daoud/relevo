package db

import (
	"fmt"
	"slices"
	"testing"
)

// TestHistoryRoundsListsOldRoundsByTheirIDs pins the pages of the history: marked rounds that
// nobody has confirmed, by binding and number, after a given one.
func TestHistoryRoundsListsOldRoundsByTheirIDs(t *testing.T) {
	d := openTestDB(t)
	ids := map[string]string{}
	for _, name := range []string{"api", "web"} {
		b := newTestBinding(name, repoSeenAt)
		b.Owner = "c1"
		ids[name] = saveBinding(t, d, b)
		saveRounds(t, d, newTestRound(ids[name], 1, OutcomeReported), newTestRound(ids[name], 2, OutcomeReported))
		b.Round, b.ServedClosed = 4, 3
		saveBinding(t, d, b)
	}
	execSQL(t, d, `UPDATE served_round SET needs = ? WHERE number > 1`, HistoryNeeds)
	confirmRound(t, d, ids["web"], 3)
	list := func(after string, number, limit int) (out []string) {
		t.Helper()
		rounds, err := d.HistoryRounds(after, number, limit)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rounds {
			out = append(out, fmt.Sprintf("%s/%d", r.BindingID, r.Number))
		}
		return out
	}
	want := []string{ids["api"] + "/2", ids["api"] + "/3", ids["web"] + "/2"}
	slices.Sort(want)
	all := list("", 0, 10)
	if !slices.Equal(all, want) {
		t.Fatalf("the history is %q, want %q", all, want)
	}
	first := all[0]
	if got := list(first[:len(first)-2], int(first[len(first)-1]-'0'), 1); !slices.Equal(got, want[1:2]) {
		t.Errorf("one after the first is %q, want %q", got, want[1:2])
	}
}

// TestOwnBindingsLeavesOutClients pins that a binding that a server holds for a client is no
// machine's own.
func TestOwnBindingsLeavesOutClients(t *testing.T) {
	d := openTestDB(t)
	mine, served := newTestBinding("api", repoSeenAt), newTestBinding("web", repoSeenAt)
	mine.LinkID, served.Owner, served.LinkID = "01THERE", "c1", "01ELSEWHERE"
	id := saveBinding(t, d, mine)
	saveBinding(t, d, served)
	if got, err := d.OwnBindings(); err != nil || !slices.Equal(got, []OwnBinding{{ID: id, Machine: d.Machine(), LinkID: "01THERE"}}) {
		t.Errorf("OwnBindings = %+v, %v", got, err)
	}
}
