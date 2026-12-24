package relevo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
	"github.com/fuad-daoud/relevo/internal/view"
)

func collectHistory(t *testing.T, rt Runtime, k *keptServer) HistoryCollected {
	t.Helper()
	res, err := CollectHistory(t.Context(), rt, HistorySource{Name: "zen", Keeper: k})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// keptHere is the id of the binding that rt makes only to keep what a server had.
func keptHere(t *testing.T, rt Runtime, served string) string {
	t.Helper()
	d, err := rt.Store.DB()
	if err != nil {
		t.Fatal(err)
	}
	return store.KeptID(served, d.Machine())
}

// strangersRound makes the round one that a machine nobody knows sent, for a repository that
// is not here.
func (k *keptServer) strangersRound(t *testing.T, rt Runtime) {
	t.Helper()
	changeBinding(t, rt, func(b *store.Binding) { b.Link = nil })
	w := &k.unconfirmedResp[0]
	w.ClientInstallation, w.ClientBindingID, w.HandedOver = "01WIPED", "01ITSBINDING", &remote.HandedOver{RepoID: "elsewhere", Role: "reviewer", Shape: "reader"}
	k.manifest.Commits, k.manifest.DirtyCommit = nil, ""
}

// syncedWith records that this machine and a peer had nothing left to give each other.
func syncedWith(t *testing.T, d *db.DB, peer string) {
	t.Helper()
	if err := d.PeerSynced(peer, db.PeerSync{SyncedAt: baseTime}, nil); err != nil {
		t.Fatal(err)
	}
}

// TestMatchedByLinkNeverByName has the server's record under the name of a binding that has
// nothing to do with it. Only an id, from either end of a link, makes the two one.
func TestMatchedByLinkNeverByName(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(t *testing.T, rt Runtime, k *keptServer)
		merged bool
	}{
		"the server names the binding": {func(t *testing.T, rt Runtime, k *keptServer) {
			k.unconfirmedResp[0].Name = "another"
			changeBinding(t, rt, func(b *store.Binding) { b.Link = nil })
		}, true},
		"the binding names the server's": {func(_ *testing.T, _ Runtime, k *keptServer) {
			k.unconfirmedResp[0].Name, k.unconfirmedResp[0].ClientBindingID = "another", ""
		}, true},
		"they share a name": {func(t *testing.T, rt Runtime, k *keptServer) {
			k.unconfirmedResp[0].ClientBindingID = ""
			changeBinding(t, rt, func(b *store.Binding) { b.Link = nil })
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt, k, _ := keptRound(t)
			k.manifest.Commits, k.manifest.DirtyCommit = nil, ""
			syncedWith(t, pairWith(t, rt, "01DESK", "desk"), "01DESK")
			tc.change(t, rt, k)
			if res := collectHistory(t, rt, k); res.Waiting != 1 {
				t.Fatalf("CollectHistory = %+v, want the round here", res)
			}
			files, err := rt.Store.SavedFiles(mustID(t, rt, "api"))
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.ContainsFunc(files, func(f db.RoundFile) bool { return f.Name == "001-runner.jsonl" }); got != tc.merged {
				t.Errorf("the binding of this machine got the round: %v, want %v", got, tc.merged)
			}
			if own, err := rt.Store.Copy(keptHere(t, rt, keptID)); (err == nil) == tc.merged || err == nil && own.Binding.Name != "api-zen" {
				t.Errorf("a binding of its own: %q, %v", own.Binding.Name, err)
			}
		})
	}
}

// TestUnmatchedGoesToTheInvitersList collects a round that no machine is linked to on the one
// that invited and on the one that was invited. The first alone makes a binding of it: off the
// live list, linked to the server's, with the server it ran on.
func TestUnmatchedGoesToTheInvitersList(t *testing.T) {
	t.Parallel()
	for _, invited := range []bool{false, true} {
		rt, k, _ := keptRound(t)
		k.strangersRound(t, rt)
		k.manifest.Events = []json.RawMessage{json.RawMessage(`{"ts":"2026-01-02T03:04:05Z","round":1,"direction":"to_planner","kind":"report","confirmed":true}`)}
		d := pairWith(t, rt, "01DESK", "desk")
		if invited {
			if err := d.Private().Tx(func(tx *db.Tx) error {
				return tx.PeerPut(db.Peer{Machine: "01DESK", Address: "127.0.0.1:1", Dials: true, PairedAt: rt.Now()})
			}); err != nil {
				t.Fatal(err)
			}
		}
		syncedWith(t, d, "01DESK")
		res := collectHistory(t, rt, k)
		own, err := rt.Store.Copy(keptHere(t, rt, keptID))
		if invited {
			if len(res.Left) != 1 || res.Waiting != 0 || !errors.Is(err, store.ErrNotFound) {
				t.Errorf("the invited machine: %+v, %v, want the round left for the other", res, err)
			}
			continue
		}
		if err != nil || res.Waiting != 1 || !slices.Equal(res.WaitingFor, []string{"desk"}) {
			t.Fatalf("the inviter: %+v, %v, want the round here", res, err)
		}
		b := own.Binding
		if b.Name != "api-zen" || b.Link == nil || b.Link.ID != keptID || b.Builder.Server != "zen" || b.Role != "reviewer" || b.Round != 1 || own.ArchivedAt.IsZero() {
			t.Errorf("the binding is %+v, removed %v", b, own.ArchivedAt)
		}
		if log, err := rt.Store.ArchivedLog(keptHere(t, rt, keptID)); err != nil || len(log) != 1 || log[0].Kind != store.KindReport || len(store.OwnLog(log)) != 1 {
			t.Errorf("its log is %+v, %v", log, err)
		}
		if live, err := rt.Store.List(); err != nil || len(live) != 1 {
			t.Errorf("the live list has %d bindings, %v, want its own one", len(live), err)
		}
		hasAll(t, d, "01DESK")
		if res := collectHistory(t, rt, k); res.Held != 1 || len(k.confirmed) != 1 {
			t.Errorf("once the other has it: %+v, confirmed %+v", res, k.confirmed)
		}
	}
}

// TestWhoTakesAnOldRound pins the rules for one machine, me, that knows a second one, desk.
func TestWhoTakesAnOldRound(t *testing.T) {
	t.Parallel()
	const refused = "not here"
	of := func(installation, binding string) remote.UnconfirmedRound {
		return remote.UnconfirmedRound{Binding: "01SERVED", ClientInstallation: installation, ClientBindingID: binding}
	}
	for name, tc := range map[string]struct {
		round    remote.UnconfirmedRound
		bindings []db.OwnBinding
		id, left string
	}{
		"mine":                                {of("me", "01MINE"), []db.OwnBinding{{ID: "01MINE", Machine: "me"}}, "01MINE", ""},
		"mine, that an old client sent":       {of("", "01MINE"), []db.OwnBinding{{ID: "01MINE", Machine: "me"}}, "01MINE", ""},
		"mine by its own link":                {of("", ""), []db.OwnBinding{{ID: "01MINE", Machine: "me", LinkID: "01SERVED"}}, "01MINE", ""},
		"mine, whose binding is gone":         {of("me", "01MINE"), nil, "", ""},
		"the desk's":                          {of("desk", "01THEIRS"), nil, "", "desk takes it"},
		"the desk's, that an old client sent": {of("", "01THEIRS"), []db.OwnBinding{{ID: "01THEIRS", Machine: "desk"}}, "", "desk takes it"},
		"the desk's by its link":              {of("", ""), []db.OwnBinding{{ID: "01THEIRS", Machine: "desk", LinkID: "01SERVED"}}, "", "desk takes it"},
		"the desk's name on a binding here":   {of("desk", "01MINE"), []db.OwnBinding{{ID: "01MINE", Machine: "me"}}, "", "desk takes it"},
		"the desk's, and kept by one that was taken out": {of("gone", "01X"), []db.OwnBinding{
			{ID: "01SERVEDKdesk", Machine: "desk", LinkID: "01SERVED"}, {ID: "01SERVEDKgone", Machine: "gone", LinkID: "01SERVED"}}, "", "desk takes it"},
		"kept by one that was taken out": {of("gone", "01X"), []db.OwnBinding{{ID: "01SERVEDKgone", Machine: "gone", LinkID: "01SERVED"}}, "", refused},
		"a stranger's":                   {of("gone", "01X"), nil, "", refused},
		"nobody's":                       {of("", ""), nil, "", refused},
	} {
		who := takers{me: "me", others: map[string]string{"desk": "desk"}, notHere: refused, own: map[string]string{}, linked: map[string][]db.OwnBinding{}}
		for _, b := range tc.bindings {
			who.add(b)
		}
		id, err := who.takes(tc.round)
		var left leftRound
		if err != nil && !errors.As(err, &left) || id != tc.id || string(left) != tc.left {
			t.Errorf("%s: taken into %q, %v, want %q, %q", name, id, err, tc.id, tc.left)
		}
	}
}

// TestOnlyOneMachineKeepsWhatNobodySent pins which machine makes a binding of a stranger's
// round. Of any two machines that are paired, one at most.
func TestOnlyOneMachineKeepsWhatNobodySent(t *testing.T) {
	t.Parallel()
	peer := func(dials bool, synced time.Time) pairedMachine {
		return pairedMachine{db.Peer{Dials: dials, PeerSync: db.PeerSync{SyncedAt: synced}}, "desk"}
	}
	for name, tc := range map[string]struct {
		paired []pairedMachine
		known  int
		want   string
	}{
		"it invited the only one":        {[]pairedMachine{peer(false, baseTime)}, 1, ""},
		"it invited both":                {[]pairedMachine{peer(false, baseTime), peer(false, baseTime)}, 2, ""},
		"it is alone":                    {nil, 0, "only one that invited another"},
		"it was invited":                 {[]pairedMachine{peer(true, baseTime)}, 1, "desk keeps such a round"},
		"it did both":                    {[]pairedMachine{peer(false, baseTime), peer(true, baseTime)}, 2, "desk keeps such a round"},
		"it does not know the other yet": {[]pairedMachine{peer(false, time.Time{})}, 1, "did not sync with desk yet"},
		"another invited a third":        {[]pairedMachine{peer(false, baseTime)}, 2, "paired with all the others"},
	} {
		got := keepsNone(tc.paired, tc.known)
		if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q in it", name, got, tc.want)
		}
	}
}

// TestAnOldRoundWithCommitsWaitsForAClone pins a stranger's round whose repository is not
// here: it is a problem that is said, the server is told nothing, and the round comes once
// there is a clone.
func TestAnOldRoundWithCommitsWaitsForAClone(t *testing.T) {
	t.Parallel()
	rt, k, b := keptRound(t)
	syncedWith(t, pairWith(t, rt, "01DESK", "desk"), "01DESK")
	commits, work := k.manifest.Commits, k.manifest.DirtyCommit
	k.strangersRound(t, rt)
	k.manifest.Commits, k.manifest.DirtyCommit = commits, work
	res := collectHistory(t, rt, k)
	if len(res.Problems) != 1 || !strings.Contains(res.Problems[0].Reason, "names no repository here") || res.Waiting+res.Held != 0 || len(k.confirmed) != 0 {
		t.Fatalf("without a clone: %+v, confirmed %+v", res, k.confirmed)
	}
	id, ok, err := RepoKey(t.Context(), rt.Git, b.Repo)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	changeBinding(t, rt, func(b *store.Binding) { b.RepoRef = captureRepo(t.Context(), rt, b.Repo) })
	k.unconfirmedResp[0].HandedOver.RepoID = id
	if res := collectHistory(t, rt, k); res.Waiting != 1 {
		t.Fatalf("with a clone: %+v", res)
	}
	for ref, sha := range keptRefs(k.manifest) {
		if got := strings.TrimSpace(runGit(t, b.Repo, "rev-parse", ref)); got != sha {
			t.Errorf("%s = %s, want %s", ref, got, sha)
		}
	}
}

// TestKilledWhileCollectingHistoryGoesOn ends the collection of an old round after each of its
// steps. What the next run leaves is what one run would have.
func TestKilledWhileCollectingHistoryGoesOn(t *testing.T) {
	t.Parallel()
	errKilled := errors.New("killed")
	for _, at := range []string{"", "manifest", "files", "commits", "rows"} {
		rt, k, b := keptRound(t)
		inst, err := installation.Load(rt.Store.Root())
		if err != nil {
			t.Fatal(err)
		}
		k.unconfirmedResp[0].ClientInstallation = inst.ID
		c := roundCollector{rt: rt, server: "zen", me: inst.ID, keeper: k, old: &oldRounds{clones: map[string]string{}}, step: func(name string) error {
			if name == at {
				return errKilled
			}
			return nil
		}}
		if c.old.takers, err = c.takers(); err != nil {
			t.Fatal(err)
		}
		if err := c.collectOld(t.Context(), k.unconfirmedResp[0]); at != "" && !errors.Is(err, errKilled) {
			t.Fatalf("after the %s: %v, want it killed", at, err)
		}
		if at != "" && len(k.confirmed) != 0 {
			t.Errorf("after the %s: confirmed %+v", at, k.confirmed)
		}
		var before int
		for range 2 {
			if res := collectHistory(t, rt, k); res.Held != 1 {
				t.Errorf("after the %s: %+v", at, res)
			}
			files, err := rt.Store.SavedFiles(mustID(t, rt, "api"))
			if err != nil || len(files) != len(k.manifest.Files)+1 || before != 0 && before != len(files) {
				t.Errorf("after the %s: %d files, %v", at, len(files), err)
			}
			before = len(files)
		}
		for ref, sha := range keptRefs(k.manifest) {
			if got := strings.TrimSpace(runGit(t, b.Repo, "rev-parse", ref)); got != sha {
				t.Errorf("after the %s: %s = %s, want %s", at, ref, got, sha)
			}
		}
	}
}

// TestCollectHistoryGoesOnAfterOneRoundAndEndsWithTheServer pins what stops a pass: not a round
// that cannot be taken, nor one that is open here, but a server that is away, or the word to stop.
func TestCollectHistoryGoesOnAfterOneRoundAndEndsWithTheServer(t *testing.T) {
	t.Parallel()
	rt, k, _ := keptRound(t)
	bad, open := k.unconfirmedResp[0], k.unconfirmedResp[0]
	bad.Binding = "../x"
	open.Round = 2
	k.unconfirmedResp = []remote.UnconfirmedRound{bad, open, k.unconfirmedResp[0]}
	res := collectHistory(t, rt, k)
	if len(res.Problems) != 1 || res.Left["the round is still open here"] != 1 || res.Held != 1 {
		t.Errorf("CollectHistory = %+v, want one problem, one left and one held", res)
	}
	if p, err := rt.Store.CollectProblems(); err != nil || len(p) != 0 {
		t.Errorf("the collection of new rounds is said to have failed: %+v, %v", p, err)
	}

	k.contentFunc = nil
	k.manifestFunc = func(string, int) (remote.Manifest, error) { return remote.Manifest{}, client.ErrUnreachable }
	if _, err := CollectHistory(t.Context(), rt, HistorySource{Name: "zen", Keeper: k}); !errors.Is(err, client.ErrUnreachable) {
		t.Errorf("a server that went away: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	k.manifestFunc = func(string, int) (remote.Manifest, error) { cancel(); return remote.Manifest{}, io.ErrUnexpectedEOF }
	if _, err := CollectHistory(ctx, rt, HistorySource{Name: "zen", Keeper: k}); !errors.Is(err, context.Canceled) {
		t.Errorf("a pass that was stopped: %v", err)
	}
	k.unconfirmedErr = client.ErrNoHistory
	if _, err := CollectHistory(t.Context(), rt, HistorySource{Name: "zen", Keeper: k}); !errors.Is(err, client.ErrNoHistory) {
		t.Errorf("a server that has no history to give: %v", err)
	}
}

// TestCollectTwiceChangesNothing takes two records of the server that are one round here, and
// one of a stranger's, again and again. The first pass tells the other machines of each merge
// once, and no later one changes a file, an entry or a row, or tells anything.
func TestCollectTwiceChangesNothing(t *testing.T) {
	t.Parallel()
	rt, k, _ := keptRound(t)
	k.manifest.Commits, k.manifest.DirtyCommit = nil, ""
	d := pairWith(t, rt, "01DESK", "desk")
	syncedWith(t, d, "01DESK")
	id := mustID(t, rt, "api")
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		return tx.PutRoundFile("api", 1, rt.Store.ReportPath("api", 1), []byte("mine\n"))
	}); err != nil {
		t.Fatal(err)
	}
	k.manifest.Row = json.RawMessage(`{"Number":1,"Outcome":"reported","Tier":"standard"}`)
	k.manifest.Events = []json.RawMessage{json.RawMessage(`{"ts":"2026-01-02T03:04:05Z","round":1,"direction":"to_planner","kind":"note","confirmed":true}`)}
	first := k.unconfirmedResp[0]
	second, strangers := first, first
	second.Binding = "01SECOND"
	strangers.Binding, strangers.ClientInstallation, strangers.ClientBindingID = "01STRANGER", "01WIPED", ""
	k.unconfirmedResp = []remote.UnconfirmedRound{first, second, strangers}
	whole := k.manifest
	k.manifestFunc = func(binding string, _ int) (remote.Manifest, error) {
		m := whole
		m.Binding = binding
		return m, nil
	}
	is := func() string {
		t.Helper()
		var all []any
		for _, of := range []string{id, keptHere(t, rt, "01STRANGER")} {
			files, err := rt.Store.SavedFiles(of)
			events, eventsErr := d.Events(of, 0)
			rounds, roundsErr := d.Rounds(of)
			if err := errors.Join(err, eventsErr, roundsErr); err != nil || len(files) == 0 || len(events) == 0 || len(rounds) == 0 {
				t.Fatalf("%s has %d files, %d entries, %d rounds, %v", of, len(files), len(events), len(rounds), err)
			}
			all = append(all, files, events, rounds)
		}
		text, err := json.Marshal(append(all, dbtest.Entries(t, d)))
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	later := func() (n int) {
		for _, e := range dbtest.Entries(t, d) {
			if e.Kind == entry.KindRound && strings.Contains(string(e.Value), `"later"`) {
				n++
			}
		}
		return n
	}
	before := later()
	if res := collectHistory(t, rt, k); res.Waiting != 3 || len(res.Problems) != 0 {
		t.Fatalf("CollectHistory = %+v, want 3 rounds here", res)
	}
	if n := later() - before; n != 2 {
		t.Errorf("two merges told %d late changes, want one each", n)
	}
	once := is()
	for range 2 {
		collectHistory(t, rt, k)
		if again := is(); again != once {
			t.Errorf("it was\n%s\nand is\n%s", once, again)
		}
	}
	hasAll(t, d, "01DESK")
	if res := collectHistory(t, rt, k); res.Held != 3 || is() != once {
		t.Errorf("once the other has them: %+v", res)
	}
}

// TestAnOldRoundLeavesTheOpenOneAsItIs merges round 1, of which the server has other words, into
// a live binding whose round 2 runs. Its status is what it was, and nothing is owed again.
func TestAnOldRoundLeavesTheOpenOneAsItIs(t *testing.T) {
	t.Parallel()
	rt, k, _ := keptRound(t)
	if err := rt.Store.AppendLog("api", store.LogEntry{
		TS: baseTime.Add(time.Hour), Round: 2, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true,
	}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []store.Kind{store.KindPrompt, store.KindReport} {
		direction := store.DirToMasterMind
		if kind == store.KindPrompt {
			direction = store.DirToBuilder
		}
		k.manifest.Events = append(k.manifest.Events, json.RawMessage(fmt.Sprintf(
			`{"ts":"2030-01-01T00:00:00Z","round":1,"direction":%q,"kind":%q,"note":"the server said so","usage":{"tokens":{"in":7}}}`, direction, kind)))
	}
	seen := func() (row view.BindingStatus, pending store.LogEntry, owed bool) {
		t.Helper()
		b, err := rt.Store.Load("api")
		if err != nil {
			t.Fatal(err)
		}
		entries, err := statusLogHead(rt, b, &row)
		if err != nil {
			t.Fatal(err)
		}
		statusLogSpend(t.Context(), rt, b, &row, entries)
		statusLogTail(b, &row, entries)
		pending, owed, err = rt.Store.PendingForMasterMind("api")
		if err != nil {
			t.Fatal(err)
		}
		return row, pending, owed
	}
	row, pending, owed := seen()
	if res := collectHistory(t, rt, k); res.Held != 1 {
		t.Fatalf("CollectHistory = %+v, want the round merged", res)
	}
	entries, err := rt.Store.ReadLog("api")
	if err != nil || len(entries) != 5 {
		t.Fatalf("the log has %d entries, %v, want the server's too", len(entries), err)
	}
	if err := rt.Store.WithLock(func(tx *store.Tx) error {
		b, err := tx.Load("api")
		b.State, b.HaltAt, rt.Now = store.StateNeedsYou, time.Time{}, func() time.Time { return baseTime.AddDate(20, 0, 0) }
		if got := stampStale(rt, tx, b).StaleSince; !got.Equal(baseTime.Add(time.Hour)) {
			t.Errorf("it waits since %v, want since round 2 began", got)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if own, _ := lastReportEntry(entries, 1); own.TS != baseTime {
		t.Errorf("the report of round 1 is %+v, want this machine's", own)
	}
	if gotRow, gotPending, gotOwed := seen(); !reflect.DeepEqual(gotRow, row) || !reflect.DeepEqual(gotPending, pending) || gotOwed != owed {
		t.Errorf("after the merge:\n%+v\n%+v %t\nwant\n%+v\n%+v %t", gotRow, gotPending, gotOwed, row, pending, owed)
	}
}

// TestARemovedKeepersRoundsAreTakenByTheNext has a machine that kept one round of a stranger's
// binding, or was given one, and was taken out before the server was told. What it left here is
// not this machine's to write, so the next one that keeps such rounds makes a binding of its own
// for them, takes every round that the server still has, and tells it.
func TestARemovedKeepersRoundsAreTakenByTheNext(t *testing.T) {
	t.Parallel()
	for _, handed := range []bool{false, true} {
		t.Run(fmt.Sprintf("handed over %t", handed), func(t *testing.T) {
			t.Parallel()
			rt, k, b := keptRound(t)
			k.strangersRound(t, rt)
			d := pairWith(t, rt, "01DESK", "desk")
			gone := pairWith(t, rt, "01GONE", "gone")
			syncedWith(t, d, "01DESK")
			theirs := store.Binding{
				RecordID: store.KeptID(keptID, "01GONE"), Name: "theirs", CWD: t.TempDir(), Round: 1, State: store.StateDone,
				Builder: store.Endpoint{Mode: store.ModeRemote, Server: "zen"}, Link: &store.RemoteLink{ID: keptID},
			}
			if err := rt.Store.Save(theirs); err != nil {
				t.Fatal(err)
			}
			storetest.GiveAway(t, rt.Store, "theirs", "01GONE", "")
			if err := gone.Tx(func(tx *db.Tx) error { return tx.MachineUnpair(rt.Now(), "01GONE") }); err != nil {
				t.Fatal(err)
			}
			second := k.unconfirmedResp[0]
			second.Round = 2
			k.unconfirmedResp = append(k.unconfirmedResp, second)
			first := k.manifest
			k.manifestFunc = func(_ string, round int) (remote.Manifest, error) {
				m := first
				m.Round, m.Files = round, nil
				return m, nil
			}
			if handed {
				id, _, err := RepoKey(t.Context(), rt.Git, b.Repo)
				if err != nil {
					t.Fatal(err)
				}
				changeBinding(t, rt, func(b *store.Binding) { b.RepoRef = captureRepo(t.Context(), rt, b.Repo) })
				for i := range k.unconfirmedResp {
					w := &k.unconfirmedResp[i]
					w.ClientInstallation, w.ClientBindingID, w.HandedOver = "", keptID, &remote.HandedOver{RepoID: id}
				}
			}
			pass := func(want int) {
				t.Helper()
				if handed {
					if n, err := CollectServer(t.Context(), rt, "zen"); err != nil || n != want {
						t.Errorf("CollectServer = %d, %v, want %d", n, err, want)
					}
				} else if res := collectHistory(t, rt, k); res.Held != want || res.Waiting != 2-want || len(res.Left)+len(res.Problems) != 0 {
					t.Errorf("CollectHistory = %+v, want %d held and the rest here", res, want)
				}
			}
			pass(0)
			hasAll(t, d, "01DESK")
			pass(2)
			if rounds, err := d.Rounds(keptHere(t, rt, keptID)); err != nil || len(rounds) != 2 {
				t.Errorf("this machine's own binding has the rounds %+v, %v, want both", rounds, err)
			}
			if is, held, err := d.BindingByID(theirs.RecordID); err != nil || !held || is.Machine != "01GONE" || is.Round != 1 {
				t.Errorf("the other machine's binding is %+v, %v", is, err)
			}
		})
	}
}

// TestAStrangersRoundIsKeptWhereSomebodyWorksInTheClone has this machine, which was the server
// itself, keep a writer's round while a live writer works in the clone of its repository.
func TestAStrangersRoundIsKeptWhereSomebodyWorksInTheClone(t *testing.T) {
	t.Parallel()
	rt, k, b := keptRound(t)
	k.strangersRound(t, rt)
	id, _, err := RepoKey(t.Context(), rt.Git, b.Repo)
	if err != nil {
		t.Fatal(err)
	}
	k.unconfirmedResp[0].HandedOver.RepoID, k.unconfirmedResp[0].HandedOver.Shape = id, store.ShapeWriter
	changeBinding(t, rt, func(b *store.Binding) {
		b.Builder, b.RepoRef = store.Endpoint{Mode: store.ModeHeadless}, captureRepo(t.Context(), rt, b.Repo)
	})
	syncedWith(t, pairWith(t, rt, "01DESK", "desk"), "01DESK")
	res, err := CollectHistory(t.Context(), rt, HistorySource{Name: "zen", Keeper: k, Here: true})
	if err != nil || res.Waiting != 1 {
		t.Fatalf("CollectHistory = %+v, %v, want the round here", res, err)
	}
	// Canonical, as the machine knows its clones: macOS resolves /var to /private/var.
	clone, err := filepath.EvalSymlinks(b.Repo)
	if err != nil {
		t.Fatal(err)
	}
	if own, err := rt.Store.Copy(keptHere(t, rt, keptID)); err != nil || own.Binding.Repo != clone || own.Binding.RepoRef == nil {
		t.Errorf("the binding is %+v, %v, want it to name the clone", own.Binding, err)
	}
}

// TestARoundWithoutARowIsPassedOnToo pins that a round of which no history has a row is told to
// the other machine, so that the server is not kept waiting for ever.
func TestARoundWithoutARowIsPassedOnToo(t *testing.T) {
	t.Parallel()
	rt, k, _ := keptRound(t)
	k.strangersRound(t, rt)
	k.manifest.Row, k.manifest.Events, k.manifest.Files = nil, nil, nil
	d := pairWith(t, rt, "01DESK", "desk")
	syncedWith(t, d, "01DESK")
	if res := collectHistory(t, rt, k); res.Waiting != 1 {
		t.Fatalf("CollectHistory = %+v, want the round here", res)
	}
	hasAll(t, d, "01DESK")
	if res := collectHistory(t, rt, k); res.Held != 1 || len(k.confirmed) != 1 {
		t.Errorf("once the desk has all: %+v, confirmed %+v", res, k.confirmed)
	}
}
