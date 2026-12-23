package relevo

import (
	"context"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// limitedView is a running round's answer with limits, from a server whose clock shows
// now.
func limitedView(now time.Time, limits ...remote.Limit) remote.BindingView {
	return remote.BindingView{
		Name: "api", Round: 1, RoundState: remote.RoundRunning, Installation: "01ZEN",
		Limits: limits, LimitsAt: now,
	}
}

func hitLimit(provider, login string, at, until time.Time) remote.Limit {
	return remote.Limit{Provider: provider, Account: login, Kind: "rate_limited", Binding: "api", HitAt: at, Until: until}
}

// limitedRT is a machine with the four logins of testAccounts for provider test, and none
// for provider other.
func limitedRT(t *testing.T, view remote.BindingView) (Runtime, *fakeRemote) {
	t.Helper()
	rt := newRuntime(t)
	rt.Candidates = candidateSet(t, testTwoProviderJSON)
	rt.Accounts = testAccounts()
	fr := &fakeRemote{getBindingResp: view}
	rt.Remote = fr
	if err := rt.Store.Save(remoteBinding("zen")); err != nil {
		t.Fatal(err)
	}
	return rt, fr
}

func poll(t *testing.T, rt Runtime) {
	t.Helper()
	if _, err := SyncRemote(context.Background(), rt); err != nil {
		t.Fatalf("SyncRemote: %v", err)
	}
}

func limitEntriesTold(t *testing.T, rt Runtime) (n int) {
	t.Helper()
	for _, e := range dbtest.Entries(t, rt.History) {
		if e.Kind == "limit" {
			n++
		}
	}
	return n
}

// TestTheNextPickAvoidsALimitHitOnAServer pins that a poll is all it takes: the login is
// gated for the status and passed over by the next pick of a round that runs here.
func TestTheNextPickAvoidsALimitHitOnAServer(t *testing.T) {
	t.Parallel()
	until := baseTime.Add(2 * time.Hour)
	hit := baseTime.Add(-time.Minute)
	rt, _ := limitedRT(t, limitedView(baseTime, hitLimit("test", "cp1", hit, until), hitLimit("other", "", hit, until)))
	poll(t, rt)
	rep, err := Status(context.Background(), rt)
	if err != nil || len(rep.Gated) != 1 || rep.Gated[0].Token != "agy/other/m" || !rep.Gated[0].Until.Equal(until) {
		t.Errorf("status shows %+v, %v, want the candidate whose only login is limited", rep.Gated, err)
	}
	if _, err := Bind(context.Background(), rt, BindOptions{Name: "webshop", Candidate: testOpencodeRef, MasterMindID: testMasterMindName, CWD: "/repo", Headless: true}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if _, err := Send(context.Background(), rt, "webshop", writePlan(t, "do it"), SendOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	b, err := rt.Store.Load("webshop")
	if err != nil || b.BuilderAccount != "cp2" {
		t.Errorf("the round runs on login %q, %v, want cp2", b.BuilderAccount, err)
	}
	entries := loadLedger(t, rt).Entries
	if len(entries) != 2 || entries[0].Subject != "test@cp1" || !entries[0].Until.Equal(until) || entries[0].Note != "hit on server zen" || entries[0].Binding != "api" {
		t.Errorf("ledger = %+v, want the server's limit with its end", entries)
	}
}

// TestALimitIsTakenFromAChainsAnswer pins the second way a server is asked: a chain there
// answers for its members at once.
func TestALimitIsTakenFromAChainsAnswer(t *testing.T) {
	t.Parallel()
	view := chainPullView("shop", string(chain.StatusRunning), 0, 0, 0)
	for i := range view.Members {
		view.Members[i].View.Limits = []remote.Limit{hitLimit("test", "", baseTime.Add(-time.Minute), baseTime.Add(time.Hour))}
		view.Members[i].View.LimitsAt = baseTime
	}
	rt := chainPullRuntime(t, chainPullFake(view))
	seedServerChain(t, rt, "shop")
	pullRounds(t, rt, "shop")
	if n := limitEntriesTold(t, rt); n != 1 {
		t.Errorf("%d limit entries in the list, want 1", n)
	}
}

// TestOnlyTheMachinesOwnQuotaIsGated pins which of a server's limits say something of this
// machine. One that does not leaves no trace, so it counts once the login is here.
func TestOnlyTheMachinesOwnQuotaIsGated(t *testing.T) {
	t.Parallel()
	hit, until := baseTime.Add(-time.Minute), baseTime.Add(time.Hour)
	unknown := hitLimit("test", "cp1", hit, until)
	unknown.Kind = "tea_break"
	for _, tc := range []struct {
		name  string
		limit remote.Limit
		want  string
		// behind is how far the server's clock is behind this machine's.
		behind time.Duration
	}{
		{"a login of both", hitLimit("test", "cp3", hit, until), "test@cp3", 0},
		{"a login this machine does not have", hitLimit("test", "theirs", hit, until), "", 0},
		{"a login of another provider here", hitLimit("other", "cp1", hit, until), "", 0},
		{"no login, and this machine names its own", hitLimit("test", "", hit, until), "", 0},
		{"no login on either side", hitLimit("other", "", hit, until), "other", 0},
		{"a provider nothing here uses", hitLimit("elsewhere", "", hit, until), "", 0},
		{"a kind from a later server", unknown, "", 0},
		{"no time", hitLimit("test", "cp1", time.Time{}, until), "", time.Minute},
		{"it ended", hitLimit("test", "cp1", hit, baseTime), "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt, _ := limitedRT(t, limitedView(baseTime.Add(-tc.behind), tc.limit))
			poll(t, rt)
			poll(t, rt)
			var got string
			for _, e := range loadLedger(t, rt).Entries {
				got += e.Subject
			}
			if got != tc.want {
				t.Errorf("gated %q, want %q", got, tc.want)
			}
			if n := limitEntriesTold(t, rt); (n == 1) != (tc.want != "") || n > 1 {
				t.Errorf("%d limit entries in the list", n)
			}
		})
	}
}

// TestALimitCountsOnceItsLoginIsHere pins that passing a limit over forgets nothing.
func TestALimitCountsOnceItsLoginIsHere(t *testing.T) {
	t.Parallel()
	rt, _ := limitedRT(t, limitedView(baseTime, hitLimit("test", "later", baseTime.Add(-time.Minute), baseTime.Add(time.Hour))))
	poll(t, rt)
	rt.Accounts = append(rt.Accounts, account.Account{Name: "later", Harness: account.OpenCode, Groups: []string{"test"}})
	poll(t, rt)
	if l := loadLedger(t, rt).Entries; len(l) != 1 || l[0].Subject != "test@later" {
		t.Errorf("ledger = %+v, want the limit of the new login", l)
	}
}

// TestAnAnswerWithoutLimitsChangesNone pins that silence is no news: an answer of a server
// that knows no limits, or no longer tells one, neither ends nor makes any.
func TestAnAnswerWithoutLimitsChangesNone(t *testing.T) {
	t.Parallel()
	rt, fr := limitedRT(t, limitedView(baseTime, hitLimit("test", "cp1", baseTime.Add(-time.Minute), time.Time{})))
	poll(t, rt)
	undated := limitedView(time.Time{}, hitLimit("test", "cp2", baseTime.Add(-time.Minute), time.Time{}))
	for _, view := range []remote.BindingView{limitedView(time.Time{}), limitedView(baseTime), undated} {
		fr.getBindingResp = view
		poll(t, rt)
	}
	if l := loadLedger(t, rt).Entries; len(l) != 1 || l[0].Subject != "test@cp1" {
		t.Errorf("ledger = %+v, want the first limit alone", l)
	}
	if n := limitEntriesTold(t, rt); n != 1 {
		t.Errorf("%d limit entries in the list, want 1", n)
	}
}

// TestAServersClockIsReadAgainstThisOne pins when a limit was hit and ends where the two
// clocks differ, and that the same limit is known again whatever the difference was.
func TestAServersClockIsReadAgainstThisOne(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		ahead    time.Duration // the server's clock, of this one's
		wantEnds time.Duration // after baseTime
	}{
		{"the server is three hours ahead", 3 * time.Hour, time.Hour},
		{"the server is three hours behind", -3 * time.Hour, time.Hour},
		{"the answer took a moment", -2 * time.Second, time.Hour - 2*time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			there := baseTime.Add(tc.ahead)
			l := hitLimit("test", "cp1", there.Add(-5*time.Minute), there.Add(time.Hour))
			rt, fr := limitedRT(t, limitedView(there, l))
			poll(t, rt)
			got := loadLedger(t, rt).Entries
			if len(got) != 1 || !got[0].At.Equal(baseTime.Add(-5*time.Minute)) || !got[0].Until.Equal(baseTime.Add(tc.wantEnds)) {
				t.Fatalf("ledger = %+v, want hit 5m ago and over in %v", got, tc.wantEnds)
			}
			fr.getBindingResp = limitedView(there.Add(90*time.Second), l)
			poll(t, rt)
			if n := limitEntriesTold(t, rt); n != 1 {
				t.Errorf("%d limit entries in the list, want 1", n)
			}
		})
	}
}

// TestALimitWithImpossibleTimesSpoilsNothing pins that a hit the server places after its own
// answer counts as now: stored as it came it would end before it began, and a ledger with
// such an entry cannot be read at all.
func TestALimitWithImpossibleTimesSpoilsNothing(t *testing.T) {
	t.Parallel()
	rt, _ := limitedRT(t, limitedView(baseTime, hitLimit("test", "cp1", baseTime.Add(3*time.Hour), baseTime.Add(time.Hour))))
	poll(t, rt)
	if l := loadLedger(t, rt).Entries; len(l) != 1 || !l[0].At.Equal(baseTime) {
		t.Errorf("ledger = %+v, want the limit as hit now", l)
	}
}

// TestAClearHereOutlivesAServersLateAnswer pins the order of a clear and a limit that this
// machine first hears of afterwards, with a server whose clock is hours ahead.
func TestAClearHereOutlivesAServersLateAnswer(t *testing.T) {
	t.Parallel()
	there := baseTime.Add(3 * time.Hour)
	rt, fr := limitedRT(t, limitedView(there))
	hitHere := availability.Entry{Kind: availability.RateLimited, Subject: "test@cp1", At: baseTime.Add(-10 * time.Minute), Source: "relevo"}
	if err := rt.Gates.Record(hitHere); err != nil {
		t.Fatal(err)
	}
	if _, removed, err := availability.Available(AvailabilityDeps(rt), "test@cp1", availability.ClearedByMasterMind); err != nil || removed != 1 {
		t.Fatalf("Available = %d, %v", removed, err)
	}
	fr.getBindingResp = limitedView(there, hitLimit("test", "cp1", there.Add(-5*time.Minute), there.Add(time.Hour)))
	poll(t, rt)
	if l := loadLedger(t, rt).Entries; len(l) != 0 {
		t.Errorf("ledger = %+v, want none: the clear is newer", l)
	}
	fr.getBindingResp = limitedView(there.Add(2*time.Minute), hitLimit("test", "cp1", there.Add(time.Minute), there.Add(time.Hour)))
	poll(t, at(rt, 2*time.Minute))
	if l := loadLedger(t, rt).Entries; len(l) != 1 {
		t.Errorf("ledger = %+v, want the limit that was hit after the clear", l)
	}
}

// TestAPollOutlivesALimitItCannotRecord pins that the round's own news arrives all the
// same.
func TestAPollOutlivesALimitItCannotRecord(t *testing.T) {
	t.Parallel()
	rt, _ := limitedRT(t, limitedView(baseTime, hitLimit("test", "cp1", baseTime.Add(-time.Minute), time.Time{})))
	rt.Gates = deafGates{rt.Gates}
	poll(t, rt)
	b, err := rt.Store.Load("api")
	if err != nil || b.Builder.RemoteStatus != string(remote.RoundRunning) {
		t.Errorf("status = %q, %v, want running", b.Builder.RemoteStatus, err)
	}
}

type deafGates struct{ availability.GateStore }

func (deafGates) Hear(time.Time, []availability.Heard) (int, error) {
	return 0, store.ErrNotFound
}

// TestALimitSaysWhoseLoginItIs pins what a server needs to tell each client of its own: the
// client whose round it was, and whether that client named the login.
func TestALimitSaysWhoseLoginItIs(t *testing.T) {
	t.Parallel()
	sent := func(candidate, login string) bool { return candidate == testOpencodeRef && login == "cp1" }
	for _, tc := range []struct {
		name         string
		owner, login string
		sent         func(string, string) bool
		unsent       bool
	}{
		{"its own round", "", "cp1", nil, false},
		{"a client's login", "alice", "cp1", sent, false},
		{"the server's login", "alice", "cp2", sent, true},
		{"nobody knows", "alice", "cp1", nil, true},
		{"no login", "alice", "", sent, false},
	} {
		rt := newRuntime(t)
		rt.LoginSent = tc.sent
		e := limitEntry(AvailabilityDeps(rt), store.Binding{Name: "api", Owner: tc.owner, BuilderCandidate: testOpencodeRef, BuilderAccount: tc.login}, baseTime, availability.LimitMatch{})
		if e.Owner != tc.owner || e.Unsent != tc.unsent {
			t.Errorf("%s: owner %q, unsent %t, want %q, %t", tc.name, e.Owner, e.Unsent, tc.owner, tc.unsent)
		}
	}
}
