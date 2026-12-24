package machinesync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
)

// met is two peers that exchanged what laptop has.
func met(t *testing.T) (laptop, zen *machine) {
	laptop, zen = newMachine(t, "laptop"), newMachine(t, "zen")
	laptop.joins(zen)
	laptop.work()
	c, _ := connects(laptop, zen)
	c.mustOnce(t)
	return laptop, zen
}

func (m *machine) noted() *changes.Head {
	m.t.Helper()
	n, err := m.db.SyncNotes()
	m.must(err)
	return n.OldCopy
}

// TestAnOldCopyIsShownBeforeItIsBelieved puts either machine back to a copy that another one has
// more of. It is shown its own entry, remembers what it is, and nothing is exchanged. The other
// one remembers whose data is old.
func TestAnOldCopyIsShownBeforeItIsBelieved(t *testing.T) {
	t.Parallel()
	for name, dials := range map[string]bool{"the one that connects": true, "the other one": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			laptop, zen := met(t)
			zen.work()
			c, _ := connects(laptop, zen)
			c.mustOnce(t)
			whole, other := laptop, zen
			if !dials {
				whole, other = zen, laptop
			}
			old := whole.copyOf()
			whole.work("more")
			c, _ = connects(laptop, zen)
			c.mustOnce(t)

			before := [2][]string{old.everything(), other.everything()}
			var w *wire
			if dials {
				c, w = connects(old, zen)
			} else {
				c, w = connects(laptop, old)
			}
			for range 2 {
				if err := c.once(t.Context()); !errors.Is(err, ErrOldCopy) {
					t.Fatalf("the exchange = %v, want ErrOldCopy", err)
				}
			}
			if err := c.failed(t.Context(), ErrOldCopy); !errors.Is(err, ErrOldCopy) {
				t.Fatal(err)
			}
			for _, what := range w.requests() {
				if strings.HasSuffix(what, "files") || what == "POST entries" {
					t.Errorf("%s was made with an old copy", what)
				}
			}
			if old.noted() == nil || other.noted() != nil {
				t.Errorf("the copy notes %v and the other machine %v, want only the copy to", old.noted(), other.noted())
			}
			if word := other.peerRow(old).Error; word != WordOldCopy {
				t.Errorf("the other machine says %q of it", word)
			}
			if word := old.peerRow(other).Error; word != "" {
				t.Errorf("the copy says %q of the other machine", word)
			}
			if !slices.Equal(old.everything(), before[0]) || !slices.Equal(other.everything(), before[1]) {
				t.Error("something was exchanged")
			}
		})
	}
}

// TestAClaimThatCannotBeShownMakesNoOldCopy has a machine say that it holds an entry of the other
// one which that never made. Whatever it shows for it, nothing is remembered and nothing exchanged.
func TestAClaimThatCannotBeShownMakesNoOldCopy(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	zen.work()
	c, _ := connects(laptop, zen)
	c.mustOnce(t)
	of := map[bool]*machine{true: zen, false: laptop} // whom the claim is about, by whether the client makes it
	for _, client := range []bool{true, false} {
		victim := of[client]
		own := victim.own()
		genuine := victim.entries(own.List, own.Number-1)[0]
		prev, _, err := victim.db.EntryHash(own.List, own.Number-1)
		victim.must(err)
		forged := genuine
		forged.Number++
		forged.Hash = changes.Hash(own.Hash, forged)
		claims := map[string]struct {
			head  changes.Head
			shown *line
			prev  []byte
		}{
			"nothing":                         {head: headWith(own, own.Number+1, forged.Hash)},
			"an entry with the old signature": {head: headWith(own, own.Number+1, forged.Hash), shown: ptr(lineOf(forged)), prev: own.Hash[:]},
			"a true entry of another number":  {head: headWith(own, own.Number+1, genuine.Hash), shown: ptr(lineOf(genuine)), prev: prev[:]},
			"another entry of a number here":  {head: headWith(own, own.Number, forged.Hash), shown: ptr(lineOf(genuine)), prev: prev[:]},
		}
		for what, claim := range claims {
			t.Run(what, func(t *testing.T) {
				if client {
					c, w := connects(laptop, zen)
					// laptop itself is honest, so what it says is written by hand.
					say := lists{Version: c.version, Now: laptop.now, Heads: headsOf([]changes.Head{claim.head}), Hashes: nil}
					status, body := w.asks(t, http.MethodPost, "heads", say)
					if status != http.StatusOK || !strings.Contains(body, `"ask":"own"`) {
						t.Fatalf("the claim is answered %d %s, want that it is to be shown", status, body)
					}
					say.Own, say.Prev = claim.shown, claim.prev
					if say.Own != nil {
						if status, _ := w.asks(t, http.MethodPost, "heads", say); status != http.StatusBadRequest {
							t.Errorf("what was shown is answered %d", status)
						}
					}
					if status, _ := w.asks(t, http.MethodGet, "entries"+query("list", zen.own().List, "after", "0"), nil); status != http.StatusConflict {
						t.Errorf("entries after it = %d, want 409", status)
					}
				} else {
					c, w := connects(laptop, zen)
					w.change = func(is string, r *http.Response) {
						changeOf("POST heads", func(body map[string]any) {
							body["heads"] = headsOf([]changes.Head{claim.head})
						})(is, r)
						changeOf("GET entries", func(body map[string]any) {
							body["entries"] = []line{}
							if claim.shown != nil {
								body["entries"] = []line{*claim.shown}
							}
						})(is, r)
						changeOf("POST hash", func(body map[string]any) { body["hash"] = claim.prev })(is, r)
					}
					if err := c.once(t.Context()); !errors.Is(err, errUnshown) && !errors.Is(err, errBadAnswer) {
						t.Errorf("the exchange = %v, want errUnshown", err)
					}
				}
				if at := victim.noted(); at != nil {
					t.Errorf("%s takes its data for an old copy: %+v", victim.name, at)
				}
			})
		}
	}
}

func ptr[T any](v T) *T { return &v }

func headWith(h changes.Head, number int64, hash [32]byte) changes.Head {
	h.Number, h.Hash = number, hash
	return h
}

// TestNothingIsAnsweredBeforeTheListsWereCompared asks for everything there is without an exchange
// that began, and in one from which a list is left out.
func TestNothingIsAnsweredBeforeTheListsWereCompared(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	zen.work()
	c, w := connects(laptop, zen)
	c.mustOnce(t)
	list := zen.own().List
	var file changes.Entry
	for _, e := range zen.entries(list, 0) {
		if len(e.Files) > 0 {
			file = e
		}
	}
	get := "files/" + file.Files[0] + query("from", "0", "list", list, "number", text(file.Number))
	all := map[string]struct {
		method, target string
		body           any
	}{
		"entries":          {http.MethodGet, "entries" + query("list", list, "after", "0"), nil},
		"entries to store": {http.MethodPost, "entries", batch{List: list, Entries: linesOf([]changes.Entry{file})}},
		"a file":           {http.MethodGet, get, nil},
		"a file to store":  {http.MethodPut, "files/" + file.Files[0] + query("from", "0", "size", "1"), []byte("x")},
	}
	for what, r := range all {
		w.to = zen.daemon()
		if status, body := w.asks(t, r.method, r.target, r.body); status != http.StatusConflict {
			t.Errorf("%s before an exchange = %d %s, want 409", what, status, body)
		}
	}
	if status, _ := w.asks(t, http.MethodGet, "wait?since=x", nil); status != http.StatusConflict {
		t.Errorf("a wait before an exchange = %d", status)
	}
	w.to.peerOf(laptop.id()).compared = true
	if status, _ := w.asks(t, http.MethodGet, get, nil); status != http.StatusOK {
		t.Errorf("a file in an exchange = %d", status)
	}
	w.to.peerOf(laptop.id()).stopped = []string{list}
	for what, r := range all {
		if status, body := w.asks(t, r.method, r.target, r.body); status != http.StatusConflict {
			t.Errorf("%s of a list that is stopped = %d %s, want 409", what, status, body)
		}
	}
}

// TestOnlyAFileThatAnEntryNamesIsGiven asks for a file under an entry that does not name it, and
// puts one that nobody asked for.
func TestOnlyAFileThatAnEntryNamesIsGiven(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	secret := zen.put("a file that no list names").Hash
	_, w := connects(laptop, zen)
	w.to.peerOf(laptop.id()).compared = true
	list := laptop.own().List
	for _, e := range zen.entries(list, 0) {
		if status, body := w.asks(t, http.MethodGet, "files/"+secret+query("from", "0", "list", list, "number", text(e.Number)), nil); status != http.StatusNotFound {
			t.Fatalf("entry %d gives a file it does not name: %d %s", e.Number, status, body)
		}
	}
	if status, _ := w.asks(t, http.MethodGet, "files/"+secret+query("from", "0", "list", list, "number", "99999"), nil); status != http.StatusNotFound {
		t.Errorf("an entry that is not there gives a file: %d", status)
	}
	if status, _ := w.asks(t, http.MethodPut, "files/"+secret+query("from", "0", "size", "1"), []byte("x")); status != http.StatusConflict {
		t.Errorf("a file that nobody asked for is taken: %d", status)
	}
	// Nor does the connecting side give what the other one asks for and no entry names.
	own := laptop.put("a file of laptop that no list names").Hash
	c, w := connects(laptop, zen)
	w.change = changeOf("POST heads", func(body map[string]any) { body["wanted"] = []need{{Hash: own}} })
	c.mustOnce(t)
	if slices.Contains(w.requests(), "PUT files") {
		t.Error("it was given")
	}
	laptop.work("more")
	w.change = changeOf("POST entries", func(body map[string]any) { body["needs"] = []need{{Hash: own}} })
	if err := c.once(t.Context()); !errors.Is(err, errBadAnswer) || slices.Contains(w.requests(), "PUT files") {
		t.Errorf("the exchange = %v with the requests %v", err, w.requests())
	}
}

// TestNoSizeOfTheOtherMachineIsTrusted sends requests whose numbers do not fit what they hold.
func TestNoSizeOfTheOtherMachineIsTrusted(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	_, w := connects(laptop, zen)
	p := w.to.peerOf(laptop.id())
	p.compared = true
	hash := laptop.put("contents").Hash
	asked := func() { p.asked = map[string]bool{hash: true} }
	asked()
	arrived := func() int64 {
		n, err := zen.files.Arrived(hash)
		zen.must(err)
		return n
	}
	for _, r := range []struct {
		name, target, body string
		want               int
		left               int64
	}{
		{"no size", "files/" + hash + "?from=0", "x", http.StatusBadRequest, 0},
		{"a size below zero", "files/" + hash + "?from=0&size=-1", "x", http.StatusBadRequest, 0},
		{"a number that is none", "files/" + hash + "?from=x&size=8", "x", http.StatusBadRequest, 0},
		{"more than its size", "files/" + hash + "?from=0&size=2", "contents", http.StatusBadRequest, 0},
		{"a piece that is too large", "files/" + hash + "?from=0&size=99999999", strings.Repeat("x", pieceSize+1), http.StatusBadRequest, 0},
		{"a first piece", "files/" + hash + "?from=0&size=8", "cont", http.StatusOK, 4},
		{"a piece from further on", "files/" + hash + "?from=6&size=8", "ts", http.StatusOK, 4},
		{"other contents than its hash", "files/" + hash + "?from=4&size=8", "ENTS", http.StatusBadRequest, 0},
	} {
		if status, body := w.asks(t, http.MethodPut, r.target, []byte(r.body)); status != r.want || arrived() != r.left {
			t.Errorf("%s = %d %s with %d bytes left, want %d with %d", r.name, status, body, arrived(), r.want, r.left)
		}
	}
	if status, body := w.asks(t, http.MethodPut, "files/"+hash+"?from=0&size=8", []byte("contents")); status != http.StatusOK || !strings.Contains(body, `"done":true`) || !zen.undamaged(hash) {
		t.Errorf("the right file = %d %s", status, body)
	}

	own := laptop.own()
	es := laptop.entries(own.List, 0)
	for what, body := range map[string]any{
		"no JSON":                 []byte("{"),
		"no entries":              batch{List: own.List},
		"entries of another list": batch{List: zen.own().List, Entries: linesOf(es[:1])},
		"entries out of order":    batch{List: own.List, Entries: linesOf([]changes.Entry{es[1], es[0]})},
		"a hash that is short":    batch{List: own.List, Entries: []line{{List: own.List, Number: 1, At: "2026-12-01T08:00:00.000Z", Hash: []byte("x")}}},
		"a time that is none":     batch{List: own.List, Entries: []line{{List: own.List, Number: 1, At: "now", Hash: make([]byte, 32)}}},
	} {
		if status, answer := w.asks(t, http.MethodPost, "entries", body); status != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", what, status, answer)
		}
	}
	for what, say := range map[string]lists{
		"a number below one":       {Version: 1, Heads: []head{{List: "l", Number: 0, Hash: make([]byte, 32)}}},
		"a head with a short hash": {Version: 1, Heads: []head{{List: "l", Number: 1, Hash: []byte("x")}}},
		"a number past every list": {Version: 1, Heads: []head{{List: "l", Number: maxNumber + 1, Hash: make([]byte, 32)}}},
		"more lists than machines": {Version: 1, Heads: slices.Repeat([]head{{List: "l", Number: 1, Hash: make([]byte, 32)}}, maxLists+1)},
	} {
		if status, _ := w.asks(t, http.MethodPost, "heads", say); status != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", what, status)
		}
	}
	for _, target := range []string{"", "nothing", "files", "entries/x"} {
		if status, _ := w.asks(t, http.MethodGet, target, nil); status != http.StatusNotFound {
			t.Errorf("%q = %d, want 404", target, status)
		}
	}
}

// TestAWrongAnswerIsNotTaken has the other machine answer wrongly to the connecting one. The
// exchange ends, nothing of the answer is stored, and the next one with right answers has it all.
func TestAWrongAnswerIsNotTaken(t *testing.T) {
	t.Parallel()
	contents := func(change func([]byte) []byte, size string) func(string, *http.Response) {
		return func(is string, r *http.Response) {
			if is != "GET files" {
				return
			}
			var body bytes.Buffer
			_, _ = body.ReadFrom(r.Body)
			r.Body = readCloser{bytes.NewReader(change(body.Bytes()))}
			if size != "" {
				r.Header.Set(sizeHeader, size)
			}
		}
	}
	is := func(b []byte) []byte { return b }
	for what, change := range map[string]func(string, *http.Response){
		"a file that is longer than it says": contents(func(b []byte) []byte { return append(b, "more"...) }, ""),
		"a file without contents":            contents(func([]byte) []byte { return nil }, ""),
		"other contents":                     contents(bytes.ToUpper, ""),
		"a file without a size":              contents(is, "none"),
		"a file with a size below zero":      contents(is, "-5"),
		"a file that never ends":             contents(is, "999999999999"),
		"entries of a wrong number": changeOf("GET entries", func(body map[string]any) {
			body["entries"] = body["entries"].([]any)[1:]
		}),
		"JSON that is none": func(is string, r *http.Response) {
			if is == "GET entries" {
				r.Body = readCloser{bytes.NewReader([]byte("<html>"))}
			}
		},
		"an answer that asks for what there is not": changeOf("POST heads", func(body map[string]any) { body["ask"] = "more" }),
		"an answer that asks for ever":              changeOf("POST heads", func(body map[string]any) { body["ask"] = askHashes }),
		"heads that are none":                       changeOf("POST heads", func(body map[string]any) { body["heads"] = []head{{Number: -1}} }),
		"a status that is none": func(_ string, r *http.Response) {
			r.StatusCode, r.Body = http.StatusTeapot, readCloser{bytes.NewReader([]byte("tea"))}
		},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			laptop, zen := newMachine(t, "laptop"), newMachine(t, "zen")
			laptop.joins(zen)
			zen.work()
			c, w := connects(laptop, zen)
			w.change = change
			if err := c.once(t.Context()); !errors.Is(err, errBadAnswer) && !errors.Is(err, errAgain) {
				t.Errorf("the exchange = %v", err)
			}
			c, _ = connects(laptop, zen)
			c.mustOnce(t)
			equal(laptop, zen)
		})
	}
}

// TestALaterPieceOfAFileIsNoLongerThanItSaid is the same of a file whose size is known already.
func TestALaterPieceOfAFileIsNoLongerThanItSaid(t *testing.T) {
	t.Parallel()
	laptop, zen := newMachine(t, "laptop"), newMachine(t, "zen")
	laptop.joins(zen)
	zen.bind("b", "b", 1, sent(1))
	zen.closes("b", "b", 1, strings.Repeat("0123456789abcdef", (pieceSize+16)/16))
	zen.finishes("b", 2)
	c, w := connects(laptop, zen)
	pieces := 0
	w.change = func(is string, r *http.Response) {
		if is != "GET files" {
			return
		}
		if pieces++; pieces == 2 {
			body, err := io.ReadAll(r.Body)
			zen.must(err)
			r.Body = readCloser{bytes.NewReader(append(body, "more"...))}
		}
	}
	if err := c.once(t.Context()); !errors.Is(err, errBadAnswer) || pieces != 2 {
		t.Errorf("after %d pieces the exchange = %v, want a bad answer", pieces, err)
	}
	c, _ = connects(laptop, zen)
	c.mustOnce(t)
	equal(laptop, zen)
}

// TestARemovedMachineIsLetGoWhileItWaits removes the other machine while its request is held. The
// request ends at once and is refused, and the connecting side sends nothing any more to one that
// was removed there.
func TestARemovedMachineIsLetGoWhileItWaits(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	c, w := connects(laptop, zen)
	_, theirs, err := c.exchange(t.Context())
	laptop.must(err)
	got := make(chan int, 1)
	go func() {
		status, _ := w.asks(t, http.MethodGet, "wait?since="+digest(zen.heads()), nil)
		got <- status
	}()
	select {
	case status := <-got:
		t.Fatalf("the wait ended before there was news: %d, since %s", status, theirs)
	case <-time.After(50 * time.Millisecond):
	}
	zen.removes(laptop.id())
	select {
	case status := <-got:
		if status != http.StatusUnauthorized {
			t.Errorf("the wait of a removed machine = %d, want 401", status)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the wait goes on")
	}

	laptop.removes(zen.id())
	n := len(w.requests())
	if err := c.once(t.Context()); !errors.Is(err, errRefused) || len(w.requests()) != n {
		t.Errorf("with a machine that was removed here: %v and %d more requests", err, len(w.requests())-n)
	}
}

// TestLostFilesAreLookedForInBounds has the other machine name other lost files in every exchange
// of one connection. What is remembered of them has an end, and the look ends with the daemon too.
func TestLostFilesAreLookedForInBounds(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	c, w := connects(laptop, zen)
	named := 0
	w.change = changeOf("POST heads", func(body map[string]any) { body["wanted"], named = lostFiles(named, MaxWanted), named+MaxWanted })
	for i := range 6 {
		c.mustOnce(t)
		if i == 0 && len(c.tried) != MaxWanted {
			t.Errorf("it looked for %d files, want %d", len(c.tried), MaxWanted)
		}
		if len(c.tried) > maxTried {
			t.Errorf("after %d exchanges it remembers %d files, want at most %d", i+1, len(c.tried), maxTried)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.findLost(ctx, []need{{Hash: "another"}}); !errors.Is(err, context.Canceled) {
		t.Errorf("after the end it goes on: %v", err)
	}
}

// lostFiles are n files that no machine has, from a number on.
func lostFiles(from, n int) (out []need) {
	for i := range n {
		out = append(out, need{Hash: fmt.Sprintf("%064x", from+i)})
	}
	return out
}

// TestLostFilesThatCannotBeAreABadAnswer has the other machine name lost files as no machine of the
// owner does. The exchange ends before anything else is asked or sent.
func TestLostFilesThatCannotBeAreABadAnswer(t *testing.T) {
	t.Parallel()
	for what, lost := range map[string][]need{
		"more than a machine remembers": lostFiles(0, MaxWanted+1),
		"a name that is too long":       {{Hash: strings.Repeat("ab", 50_000)}},
		"a name that is no hash":        {{Hash: strings.Repeat("xy", 32)}},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			laptop, zen := met(t)
			laptop.work("more")
			c, w := connects(laptop, zen)
			w.change = changeOf("POST heads", func(body map[string]any) { body["wanted"] = lost })
			if err := c.once(t.Context()); !errors.Is(err, errBadAnswer) {
				t.Errorf("the exchange = %v, want a bad answer", err)
			}
			if got := w.requests(); !slices.Equal(got, []string{"POST heads"}) || len(c.tried) > 0 {
				t.Errorf("it made the requests %v and remembers %d files", got, len(c.tried))
			}
		})
	}
}

// TestAMachineHasOneRequestHeld has a machine wait twice at once, as one does whose connection was
// lost without a word. The first wait ends, so that those of one machine do not pile up here.
func TestAMachineHasOneRequestHeld(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	c, w := connects(laptop, zen)
	c.mustOnce(t)
	since := "wait?since=" + digest(zen.heads())
	p := w.to.peerOf(laptop.id())
	p.endWait = nil // that of the exchange before
	first, second := make(chan int, 1), make(chan int, 1)
	wait := func(got chan<- int) {
		status, _ := w.asks(t, http.MethodGet, since, nil)
		got <- status
	}
	go wait(first)
	eventually(t, "the first is held", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.endWait != nil
	})
	go wait(second)
	select {
	case status := <-first:
		if status != http.StatusConflict {
			t.Errorf("the first wait = %d, want 409, after which its machine pauses", status)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("two waits of one machine are held")
	}
	select {
	case status := <-second:
		t.Errorf("the second one ended too: %d", status)
	case <-time.After(50 * time.Millisecond):
	}
	zen.set(config.Policy, `{"max_switches":9}`)
	if status := <-second; status != http.StatusOK {
		t.Errorf("the second wait = %d", status)
	}
}

// TestAFailureHereSaysNothingOfThisMachineThere breaks the store under a request. The answer has a
// word for it and neither a path nor the text of the error.
func TestAFailureHereSaysNothingOfThisMachineThere(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	_, w := connects(laptop, zen)
	zen.close()
	status, body := w.asks(t, http.MethodPost, "heads", lists{Version: 1, Now: zen.now})
	if status != http.StatusInternalServerError || body != `{"error":"internal","message":"`+errThere.Error()+`"}` {
		t.Errorf("a store that fails = %d %s", status, body)
	}
}

// TestTheClockThatIsOffIsRemembered pins what is known of the other clock: from the exchange, and
// from the refusal of a request whose time is too far off for one.
func TestTheClockThatIsOffIsRemembered(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	zen.now = zen.now.Add(3 * time.Minute)
	c, w := connects(laptop, zen)
	c.mustOnce(t)
	if a, b := laptop.peerRow(zen).Skew, zen.peerRow(laptop).Skew; a != 3*time.Minute || b != -3*time.Minute {
		t.Errorf("the clocks are %s and %s apart, want 3m and -3m", a, b)
	}
	w.change = func(_ string, r *http.Response) {
		r.StatusCode, r.Body = http.StatusUnauthorized, readCloser{bytes.NewReader([]byte(`{"error":"stale"}`))}
		r.Header.Set("Date", laptop.now.Add(-time.Hour).Format(http.TimeFormat))
	}
	err := c.turn(t.Context())
	if row := laptop.peerRow(zen); !errors.Is(err, errClock) || row.Skew != -time.Hour || row.Error != WordClock {
		t.Errorf("the turn = %v, and the peer is %+v", err, row)
	}
}

// TestAnIdleExchangeWritesNothing repeats an exchange that has nothing to give. Only the time is
// saved, once a minute.
func TestAnIdleExchangeWritesNothing(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	c, w := connects(laptop, zen)
	saves := 0
	c.Peers, w.to.deps.Peers = saved{laptop, &saves}, saved{zen, &saves}
	c.mustOnce(t)
	saves = 0
	var watched []*db.Commits
	for _, m := range []*machine{laptop, zen} {
		for _, d := range []*db.DB{m.db, m.db.Private()} {
			w, err := d.Commits(t.Context())
			m.must(err)
			t.Cleanup(w.Close)
			watched = append(watched, w)
		}
	}
	c.Now = func() time.Time { return laptop.now }
	for range 3 {
		laptop.now = laptop.now.Add(time.Second)
		c.mustOnce(t)
	}
	for i, w := range watched {
		if wrote, err := w.Any(t.Context()); err != nil || wrote {
			t.Errorf("an exchange without news wrote to database %d: %t, %v", i, wrote, err)
		}
	}
	// Not even a transaction, as that would wait for the writes of others.
	if saves != 0 {
		t.Errorf("exchanges without news saved %d times what they left", saves)
	}
	laptop.now = laptop.now.Add(2 * syncedEvery)
	c.mustOnce(t)
	if at := laptop.peerRow(zen).SyncedAt; !at.Equal(laptop.now) {
		t.Errorf("synced at %s, want %s", at, laptop.now)
	}
}

// saved counts how often what an exchange left is saved.
type saved struct {
	*machine
	n *int
}

func (s saved) PeerSynced(machine string, v db.PeerSync, heads []changes.Head) error {
	*s.n++
	return s.machine.PeerSynced(machine, v, heads)
}

// TestAStoppedListIsLeftOutOfAnExchange has two machines with a list in two versions. Neither
// gives the other an entry of it or a file that only it names, and the other lists go on. What
// cannot come is not counted as something to wait for.
func TestAStoppedListIsLeftOutOfAnExchange(t *testing.T) {
	t.Parallel()
	for name, is := range map[string]struct{ turned, lostThere bool }{
		"the longer version asks":                       {false, false},
		"the shorter version asks":                      {true, false},
		"the longer version asks one that lost a file":  {false, true},
		"the shorter version asks one that lost a file": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b, c := twoVersions(t)
			if is.turned {
				b, c = c, b
			}
			b.joins(c)
			list := a.own().List
			before := [2]int{len(b.entries(list, 0)), len(c.entries(list, 0))}
			es := a.entries(list, 0)
			lost := es[slices.IndexFunc(es, func(e changes.Entry) bool { return len(e.Files) > 0 })].Files[0]
			loser := b
			if is.lostThere {
				loser = c
			}
			loser.damage(lost, true)
			loser.must(Want(loser, lost))
			b.works("b", 1)
			c.works("c", 1)
			on, w := connects(b, c)
			on.send = func(ctx context.Context, method, target string, body []byte) (*http.Response, error) {
				if strings.Contains(target, "entries") && strings.Contains(target+string(body), list) || strings.Contains(target, lost) {
					t.Errorf("%s %s %.200s of a list that is stopped", method, target, body)
				}
				return w.send(ctx, method, target, body)
			}
			on.mustOnce(t)
			if after := [2]int{len(b.entries(list, 0)), len(c.entries(list, 0))}; after != before || before[0] == before[1] {
				t.Errorf("the versions had %v entries and have %v", before, after)
			}
			for _, m := range [][2]*machine{{b, c}, {c, b}} {
				if last, _, err := m[1].db.ListOf(m[0].own().List); err != nil || last.Number != m[0].own().Number {
					t.Errorf("%s has the list of %s up to %d, %v, want %d", m[1].name, m[0].name, last.Number, err, m[0].own().Number)
				}
				if row := m[0].peerRow(m[1]); row.Behind != 0 || row.SyncedAt.IsZero() {
					t.Errorf("%s is %d behind %s and synced with it at %s", m[0].name, row.Behind, m[1].name, row.SyncedAt)
				}
			}
		})
	}
}

// TestAWaitThatIsNotAnsweredEnds pins that the wait for news ends soon after the other machine
// should have ended it. Every other request ends with the client that sends it.
func TestAWaitThatIsNotAnsweredEnds(t *testing.T) {
	t.Parallel()
	laptop, zen := met(t)
	c, w := connects(laptop, zen)
	waits := 0
	c.send = func(ctx context.Context, method, target string, body []byte) (*http.Response, error) {
		if !strings.Contains(target, "wait") {
			return w.send(ctx, method, target, body)
		}
		waits++
		if end, ok := ctx.Deadline(); !ok || time.Until(end) > holdTime+answerGrace {
			t.Errorf("it waits until %s, %t", end, ok)
		}
		return nil, context.DeadlineExceeded
	}
	if err := c.turn(t.Context()); !errors.Is(err, errAway) || waits != 1 {
		t.Errorf("after %d waits: %v, want a machine that is away", waits, err)
	}
}

// lines is what was logged.
type lines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lines) with(text string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.buf.String(), text)
}

// TestOneLineForEachStateOfAConnection is not parallel, because the log is the process's.
func TestOneLineForEachStateOfAConnection(t *testing.T) {
	var log lines
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(was)
	laptop, zen := newMachine(t, "laptop"), newMachine(t, "zen")
	laptop.joins(zen)
	w := &wire{from: laptop.id(), to: zen.daemon(), before: func(int, string) bool { return true }}
	stop := running(t, laptop.daemon(), w, zen.id())
	eventually(t, "three tries", func() bool { return len(w.requests()) >= 3 })
	if n := log.with("nothing is exchanged with another machine"); n != 1 {
		t.Errorf("%d lines for a machine that is away, want 1", n)
	}
	w.mu.Lock()
	w.before = nil
	w.mu.Unlock()
	eventually(t, "the exchange", same(laptop, zen))
	eventually(t, "the line of it", func() bool { return log.with("connected to another machine") == 1 })
	stop()
	if n := log.with("machine=zen"); n != 2 {
		t.Errorf("%d lines name zen, want 2", n)
	}
}

// TestAnEntryThatIsNotTakenIsToldOnce sends two entries of a kind that nobody here knows, each way.
// They are kept, and the log has one line for the reason. It is not parallel, because the log is
// the process's.
func TestAnEntryThatIsNotTakenIsToldOnce(t *testing.T) {
	var log lines
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(was)
	laptop, zen := met(t)
	c, _ := connects(laptop, zen)
	c.mustOnce(t)
	for _, key := range []string{"d1", "d2"} {
		for _, m := range []*machine{laptop, zen} {
			m.write(func(t *db.Tx) error {
				_, err := changes.Append(t, m.now, "drawing", key, map[string]string{"line": key}, nil)
				return err
			})
		}
	}
	c.mustOnce(t)
	c.mustOnce(t)
	for _, m := range []*machine{laptop, zen} {
		if n := len(m.waiting()); n != 2 {
			t.Errorf("%s keeps %d entries, want 2", m.name, n)
		}
	}
	if n := log.with("a change of another machine: "); n != 2 {
		t.Errorf("%d lines, want one on each machine", n)
	}
}

// TestReasonsAreToldInBounds has more reasons than are remembered, each of them long. It is not
// parallel, because the log is the process's.
func TestReasonsAreToldInBounds(t *testing.T) {
	var log lines
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(was)
	x := New(Deps{}, nil)
	for i := range maxTold + 5 {
		x.tell(text(int64(i))+strings.Repeat("x", 2*toldSize), "number", i)
	}
	if n := log.with("a change of another machine: "); n != maxTold {
		t.Errorf("%d reasons were logged, want %d", n, maxTold)
	}
	if n := log.with(strings.Repeat("x", toldSize)); n != 0 {
		t.Errorf("%d reasons were logged whole", n)
	}
}

// TestNewsOfThisAndOfOtherProcesses waits for an entry that this process adds, and for one that
// comes through another handle, as from another process. What changes no list is no news.
func TestNewsOfThisAndOfOtherProcesses(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "laptop")
	other, err := db.Open(m.dir, db.Options{Machine: m.id(), Label: m.name})
	m.must(err)
	t.Cleanup(func() { _ = other.Close() })
	for name, c := range map[string]struct {
		every time.Duration
		write func(value string)
	}{
		"this process":    {time.Hour, func(v string) { m.set(config.Policy, v) }},
		"another process": {time.Millisecond, func(v string) { _, err := config.Open(other).Put(config.Policy, []byte(v)); m.must(err) }},
	} {
		t.Run(name, func(t *testing.T) {
			got := make(chan error, 1)
			go func() { got <- m.deps().news(t.Context(), digest(m.heads()), c.every) }()
			m.write(func(tx *db.Tx) error { return tx.MetaPut("not an entry", name) })
			select {
			case err := <-got:
				t.Fatalf("it ended without an entry: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			c.write(`{"max_switches":` + text(int64(len(name))) + `}`)
			select {
			case err := <-got:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the entry was missed")
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.deps().news(ctx, digest(m.heads()), time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("news after the end = %v", err)
	}
	if err := m.deps().news(t.Context(), "another state", time.Hour); err != nil {
		t.Errorf("news of what was there before = %v", err)
	}
}

// TestAnExchangeAppliesWhatCameOnBothSides pins the two places where what arrived is applied: the
// end of the exchange here, and the wait that follows it there. It runs again only after news.
func TestAnExchangeAppliesWhatCameOnBothSides(t *testing.T) {
	t.Parallel()
	laptop, zen := newMachine(t, "laptop"), newMachine(t, "zen")
	laptop.joins(zen)
	c, w := connects(laptop, zen)
	var here, there int
	c.arrived, w.to.arrived = func() { here++ }, func() { there++ }
	c.mustOnce(t)
	c.mustOnce(t)
	if here != 1 || there != 1 {
		t.Errorf("after the first exchange and one without news: %d here and %d there, want 1 and 1", here, there)
	}
	laptop.work()
	c.mustOnce(t)
	if here != 1 || there != 2 {
		t.Errorf("after news for zen: %d here and %d there, want 1 and 2", here, there)
	}
	zen.work()
	c.mustOnce(t)
	if here != 2 || there != 2 {
		t.Errorf("after news for laptop: %d here and %d there, want 2 and 2", here, there)
	}
}

// TestLacks counts what a peer is not known to have.
func TestLacks(t *testing.T) {
	t.Parallel()
	laptop, zen := newMachine(t, "laptop"), newMachine(t, "zen")
	if got, err := Lacks(laptop.db); err != nil || got != nil {
		t.Errorf("without a peer: %v, %v", got, err)
	}
	laptop.joins(zen)
	c, _ := connects(laptop, zen)
	c.mustOnce(t)
	c.mustOnce(t)
	for _, more := range []int64{0, 1, 2} {
		if got, err := Lacks(laptop.db); err != nil || got[zen.id()] != more {
			t.Errorf("after %d changes: %v, %v", more, got, err)
		}
		laptop.set(config.Policy, `{"max_switches":`+text(more+1)+`}`)
	}
	laptop.must(laptop.db.NoteSync(func(n *db.SyncNotes) { n.Stopped = map[string][]string{zen.id(): {laptop.own().List}} }))
	if got, err := Lacks(laptop.db); err != nil || got[zen.id()] != 0 {
		t.Errorf("of a list that is stopped: %v, %v", got, err)
	}
}
