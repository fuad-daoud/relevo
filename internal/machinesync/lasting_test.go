package machinesync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
)

// TestAnExchangeEndsWhatTheOneBeforeAllowed keeps the daemon of one machine up over two exchanges.
// The first allows everything, and the second ends at the look at the lists.
func TestAnExchangeEndsWhatTheOneBeforeAllowed(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]error{"an old copy": ErrOldCopy, "another version": errVersion} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			laptop, zen := met(t)
			zen.work()
			old := laptop.copyOf()
			laptop.work("more")
			c, w := connects(laptop, zen)
			c.mustOnce(t)

			list := zen.own().List
			es := zen.entries(list, 0)
			with := es[slices.IndexFunc(es, func(e changes.Entry) bool { return len(e.Files) > 0 })]
			file, wanted := with.Files[0], strings.Repeat("ab", 32)
			all := func(want int) {
				t.Helper()
				// The first exchange can have asked for a file that did not come.
				if want == http.StatusOK {
					w.to.peerOf(laptop.id()).asked[wanted] = true
				}
				for _, r := range []struct {
					method, target string
					body           any
				}{
					{http.MethodGet, "entries" + query("list", list, "after", "0"), nil},
					{http.MethodPost, "entries", batch{List: list, Entries: linesOf(es[:1])}},
					{http.MethodGet, "files/" + file + query("from", "0", "list", list, "number", text(with.Number)), nil},
					{http.MethodPut, "files/" + wanted + query("from", "0", "size", "2"), []byte("x")},
					{http.MethodGet, "wait?since=others", nil},
				} {
					if status, body := w.asks(t, r.method, r.target, r.body); status != want {
						t.Errorf("%s %.20s = %d %.200s, want %d", r.method, r.target, status, body, want)
					}
				}
			}
			all(http.StatusOK)
			next := c
			if errors.Is(want, ErrOldCopy) {
				next = old.daemon().client(t, zen.id(), w.send)
			} else {
				next.version = 2
			}
			if err := next.once(t.Context()); !errors.Is(err, want) {
				t.Fatalf("the second exchange = %v, want %v", err, want)
			}
			all(http.StatusConflict)
		})
	}
}

// TestWhatCameBeforeARestartIsApplied cuts the exchange of two edits of one setting where one of
// the two has stored the other's edit and not looked for conflicts yet. Both daemons start again,
// and nothing more comes to that machine. Its owner is told of the lost edit all the same.
func TestWhatCameBeforeARestartIsApplied(t *testing.T) {
	t.Parallel()
	for at, side := range map[string]int{"POST entries": 0, "GET wait": 1} {
		t.Run(at, func(t *testing.T) {
			t.Parallel()
			laptop, zen := met(t)
			laptop.edits(1111, time.Minute)
			zen.edits(2222, 2*time.Minute)
			c, w := connects(laptop, zen)
			w.before = func(_ int, what string) bool { return what == at }
			if err := c.once(t.Context()); !errors.Is(err, errAway) {
				t.Fatalf("the cut exchange = %v", err)
			}
			m := []*machine{laptop, zen}[side]
			wantConflicts(m)
			running(t, laptop.daemon(), &wire{from: laptop.id(), to: zen.daemon()}, zen.id())
			eventually(t, "the conflict on "+m.name, func() bool { return len(m.conflicts()) == 1 })
		})
	}
}

// TestWhatAnAnswerMeansForThePeer pins which answers make the connecting side note something of
// the other machine, and which only end the exchange.
func TestWhatAnAnswerMeansForThePeer(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change func(string, *http.Response)
		want   error
		word   string
	}{
		"it is busy": {func(what string, r *http.Response) {
			if what == "POST entries" {
				r.StatusCode, r.Body = http.StatusServiceUnavailable, readCloser{bytes.NewReader([]byte(`{"error":"busy"}`))}
			}
		}, errAway, ""},
		"it found an old copy": {changeOf("POST heads", func(body map[string]any) { body["old_copy"] = true }), ErrOldCopy, WordOldCopy},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			laptop, zen := met(t)
			laptop.work("more")
			on, w := connects(laptop, zen)
			w.change = c.change
			if err := on.turn(t.Context()); !errors.Is(err, c.want) {
				t.Errorf("the turn = %v, want %v", err, c.want)
			}
			if word := laptop.peerRow(zen).Error; word != c.word {
				t.Errorf("it is noted as %q, want %q", word, c.word)
			}
			if c.word == WordOldCopy && slices.Contains(w.requests(), "POST entries") {
				t.Error("entries were given")
			}
		})
	}
}

// TestAPeerThatNeverGoesOnIsLeft has the other machine take entries without getting any further.
func TestAPeerThatNeverGoesOnIsLeft(t *testing.T) {
	t.Parallel()
	first := map[string]any(nil)
	for name, c := range map[string]struct {
		change func(string, *http.Response)
		want   error
	}{
		"it needs one file for ever": {func(what string, r *http.Response) {
			changeOf("POST entries", func(body map[string]any) {
				if first == nil {
					first = map[string]any{"number": body["number"], "needs": body["needs"]}
				}
				body["number"], body["needs"] = first["number"], first["needs"]
			})(what, r)
			if what == "PUT files" {
				r.StatusCode, r.Body = http.StatusOK, readCloser{bytes.NewReader([]byte(`{"done":true}`))}
			}
		}, errBadAnswer},
		"it has less than before": {changeOf("POST entries", func(body map[string]any) { body["number"], body["needs"] = 1, nil }), errAgain},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			laptop, zen := met(t)
			laptop.work("more")
			on, w := connects(laptop, zen)
			w.change = c.change
			w.before = func(n int, _ string) bool { return n > 50 }
			if err := on.once(t.Context()); !errors.Is(err, c.want) {
				t.Errorf("after %d requests the exchange = %v, want %v", len(w.requests()), err, c.want)
			}
		})
	}
}

// endsAfter is a context that ends once it was asked a number of times whether it has.
type endsAfter struct {
	context.Context
	left int
}

func (c *endsAfter) Err() error {
	if c.left--; c.left < 0 {
		return context.Canceled
	}
	return nil
}

// TestADaemonThatStopsDuringABatchDidNotFail ends the other daemon after it stored the first entry
// of a batch. That is no failure for its peer to remember, and the next exchange goes on there.
func TestADaemonThatStopsDuringABatchDidNotFail(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	own := laptop.own()
	laptop.edits(1111, time.Minute)
	laptop.edits(2222, 2*time.Minute)
	c, w := connects(laptop, zen)
	c.send = func(ctx context.Context, method, target string, body []byte) (*http.Response, error) {
		if method != http.MethodPost || !strings.HasSuffix(target, "entries") {
			return w.send(ctx, method, target, body)
		}
		r := httptest.NewRequestWithContext(&endsAfter{Context: ctx, left: 1}, method, target, bytes.NewReader(body))
		got := httptest.NewRecorder()
		w.to.Answer(w.from, got, r)
		return got.Result(), nil
	}
	if err := c.turn(t.Context()); !errors.Is(err, errAgain) {
		t.Errorf("the turn = %v, want errAgain", err)
	}
	if word := laptop.peerRow(zen).Error; word != "" {
		t.Errorf("zen is noted as %q", word)
	}
	if l, _, err := zen.db.ListOf(own.List); err != nil || l.Number != own.Number+1 {
		t.Errorf("zen has the list up to %d, %v, want %d", l.Number, err, own.Number+1)
	}
	c.send = w.send
	c.mustOnce(t)
	equal(laptop, zen)
}

// TestFilesThatNobodyHasMakeRoom fills the list of lost files with ones that no machine has. One
// that is noted later is looked for and comes back.
func TestFilesThatNobodyHasMakeRoom(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	var nobodys []string
	for i := range MaxWanted + 5 {
		nobodys = append(nobodys, fmt.Sprintf("%064x", i))
	}
	laptop.must(Want(laptop, nobodys...))
	if got := laptop.wanted(); len(got) != MaxWanted {
		t.Fatalf("it looks for %d files, want %d", len(got), MaxWanted)
	}
	lost := laptop.saved()[0]
	laptop.damage(lost, true)
	laptop.must(Want(laptop, lost, lost))
	if got := laptop.wanted(); len(got) != MaxWanted || got[MaxWanted-1] != lost || got[MaxWanted-2] == lost {
		t.Errorf("it looks for %d files, and last for %v", len(got), got[MaxWanted-2:])
	}
	c, _ := connects(laptop, zen)
	c.mustOnce(t)
	if !laptop.undamaged(lost) || slices.Contains(laptop.wanted(), lost) {
		t.Error("the file did not come back")
	}
}

// TestWhatAMachineMayPutHasAnEnd has a machine send one entry after another under one number, each
// with files that are not here, and put none of them. It has to begin again at some point.
func TestWhatAMachineMayPutHasAnEnd(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	_, w := connects(laptop, zen)
	p := w.to.peerOf(laptop.id())
	p.compared, p.asked = true, map[string]bool{}
	own := laptop.own()
	const each = maxAsked/2 + 1
	for i, want := range []int{http.StatusOK, http.StatusOK, http.StatusConflict} {
		e := changes.Entry{List: own.List, Number: own.Number + 1, At: laptop.now, Kind: "weather", Key: "k", Value: []byte(`{}`)}
		for _, n := range lostFiles(i*each, each) {
			e.Files = append(e.Files, n.Hash)
		}
		entry.Sign(laptop.key(), own.Hash, &e)
		if status, body := w.asks(t, http.MethodPost, "entries", batch{List: own.List, Entries: linesOf([]changes.Entry{e})}); status != want {
			t.Errorf("entry %d = %d %.200s, want %d", i, status, body, want)
		}
	}
	if len(p.asked) != 2*each {
		t.Errorf("it may put %d files, want %d", len(p.asked), 2*each)
	}
}

// TestWhatIsNoFileIsNotLookedFor has a machine say that it lost a file whose name is no hash, of an
// entry that names it. The entry is kept, and the exchanges after it go on.
func TestWhatIsNoFileIsNotLookedFor(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	_, w := connects(laptop, zen)
	w.to.peerOf(laptop.id()).compared = true
	own := laptop.own()
	e := changes.Entry{List: own.List, Number: own.Number + 1, At: laptop.now, Kind: "weather", Key: "k", Value: []byte(`{}`), Files: []string{"no hash"}}
	entry.Sign(laptop.key(), own.Hash, &e)
	if status, body := w.asks(t, http.MethodPost, "entries", batch{List: own.List, Entries: linesOf([]changes.Entry{e}), Gone: e.Files}); status != http.StatusOK {
		t.Fatalf("the entry = %d %s", status, body)
	}
	if l, _, err := zen.db.ListOf(own.List); err != nil || l.Number != e.Number {
		t.Errorf("zen has the list up to %d, %v, want %d", l.Number, err, e.Number)
	}
	if got := zen.wanted(); len(got) > 0 {
		t.Errorf("zen looks for %q", got)
	}
	c, _ := connects(zen, laptop)
	if err := c.findLost(t.Context(), nil); err != nil {
		t.Errorf("the look for lost files = %v", err)
	}
}

// TestALostFileIsLookedForAgainWithTheNextConnection has the other machine not know the file at
// first. That does not end the exchange, and the file is asked for again after one that failed.
func TestALostFileIsLookedForAgainWithTheNextConnection(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	lost := laptop.saved()[0]
	laptop.damage(lost, true)
	laptop.must(Want(laptop, lost))
	laptop.now = laptop.now.Add(2 * syncedEvery)
	w := &wire{from: laptop.id(), to: zen.daemon()}
	w.change = func(what string, r *http.Response) {
		if what == "GET files" {
			status, body := refusalOf(errNotFound)
			raw, _ := json.Marshal(body)
			r.StatusCode, r.Body = status, readCloser{bytes.NewReader(raw)}
		}
	}
	running(t, laptop.daemon(), w, zen.id())
	eventually(t, "the exchange without the file", func() bool { return laptop.peerRow(zen).SyncedAt.Equal(laptop.now) })
	if got := laptop.wanted(); !slices.Equal(got, []string{lost}) || !slices.Contains(w.requests(), "GET files") {
		t.Errorf("it looks for %v after the requests %v", got, w.requests())
	}
	cut := false
	w.mu.Lock()
	w.change = nil
	w.before = func(_ int, what string) bool {
		now := what == "POST heads" && !cut
		cut = cut || now
		return now
	}
	w.mu.Unlock()
	laptop.set(config.Servers, server(1111)) // news, so that the wait ends
	eventually(t, "the file", func() bool { return laptop.undamaged(lost) && len(laptop.wanted()) == 0 })
}

// TestAMachineThatJoinsAgainIsNotedAnew has two machines join again while both daemons run. What
// their exchanges left is saved in the new rows, though it is what was saved in the old ones.
func TestAMachineThatJoinsAgainIsNotedAnew(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	c, _ := connects(laptop, zen)
	again := func() {
		t.Helper()
		for m, of := range map[*machine]*machine{laptop: zen, zen: laptop} {
			m.must(m.db.Private().Tx(func(tx *db.Tx) error { return tx.PeerPut(db.Peer{Machine: of.id(), PairedAt: m.now}) }))
			if row := m.peerRow(of); row.PeerSync != (db.PeerSync{}) {
				t.Fatalf("the new row of %s has %+v", of.name, row)
			}
		}
	}
	c.mustOnce(t)
	again()
	c.mustOnce(t)
	for m, of := range map[*machine]*machine{laptop: zen, zen: laptop} {
		if row := m.peerRow(of); !row.SyncedAt.Equal(m.now) || row.Version != 1 {
			t.Errorf("%s has %+v of %s", m.name, row.PeerSync, of.name)
		}
	}
	for range 2 {
		if err := c.failed(t.Context(), errClock); !errors.Is(err, errClock) {
			t.Fatal(err)
		}
		if word := laptop.peerRow(zen).Error; word != WordClock {
			t.Errorf("a clock that is wrong is noted as %q", word)
		}
		again()
	}
}
