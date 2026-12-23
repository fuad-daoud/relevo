package machinesync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
)

// daemon is a machine whose exchanges run. Its folder is the one of the machine, and what it
// keeps in memory goes with it.
func (m *machine) daemon() *Exchange {
	d := m.deps()
	d.DB, d.Files = m.db.SharedOnly(), nil
	d.Config = config.Open(d.DB)
	x := New(d, nil)
	x.lookEvery, x.turnEvery = 5*time.Millisecond, time.Millisecond
	return x
}

// joins makes two machines peers, of which m is the one that connects.
func (m *machine) joins(to *machine) {
	m.t.Helper()
	pair(m, to)
	m.must(m.db.Private().Tx(func(t *db.Tx) error {
		return t.PeerPut(db.Peer{Machine: to.id(), Address: "zen:7433", Dials: true, PairedAt: m.now})
	}))
	to.must(to.db.Private().Tx(func(t *db.Tx) error { return t.PeerPut(db.Peer{Machine: m.id(), PairedAt: m.now}) }))
}

func (m *machine) peerRow(of *machine) db.Peer {
	m.t.Helper()
	rows, err := m.db.Peers()
	m.must(err)
	for _, r := range rows {
		if r.Machine == of.id() {
			return r
		}
	}
	m.t.Fatalf("%s has no peer %s", m.name, of.name)
	return db.Peer{}
}

var errCut = errors.New("connection reset")

// wire hands the requests of one machine to another, as the listener does once it has checked who
// sent them.
type wire struct {
	from string
	to   *Exchange

	mu sync.Mutex
	// seen are the requests that were made, without the numbers and hashes in them.
	seen []string
	// before and after cut the connection where they say so, with the request on its way there or
	// its answer on the way back.
	before, after func(n int, what string) bool
	// change makes another answer of one.
	change func(what string, r *http.Response)
}

func (w *wire) send(ctx context.Context, method, target string, body []byte) (*http.Response, error) {
	what := method + " " + strings.TrimPrefix(target, base)
	what, _, _ = strings.Cut(what, "?")
	if dir, _, file := strings.Cut(what, "files/"); file {
		what = dir + "files"
	}
	w.mu.Lock()
	n := len(w.seen)
	w.seen = append(w.seen, what)
	before, after, change, to := w.before, w.after, w.change, w.to
	w.mu.Unlock()
	if before != nil && before(n, what) {
		return nil, errCut
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r := httptest.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	got := httptest.NewRecorder()
	to.Answer(w.from, got, r)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if after != nil && after(n, what) {
		return nil, errCut
	}
	out := got.Result()
	if change != nil {
		change(what, out)
	}
	return out, nil
}

func (w *wire) requests() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.seen)
}

// client is the connecting side of one exchange, without the loop around it.
func (x *Exchange) client(t testing.TB, machine string, send sender) *client {
	t.Helper()
	d, err := x.with(machine)
	if err != nil {
		t.Fatal(err)
	}
	return &client{Exchange: x, Deps: d, peer: &peer{unsettled: true}, send: send, tried: map[string]bool{}}
}

// connects returns the two sides, of which from connects to to.
func connects(from, to *machine) (*client, *wire) {
	w := &wire{from: from.id(), to: to.daemon()}
	return from.daemon().client(from.t, to.id(), w.send), w
}

// once is one exchange with the wait that ends it. The wait names lists that are not those there,
// so it is answered as soon as what came was applied.
func (c *client) once(ctx context.Context) error {
	if _, _, err := c.exchange(ctx); err != nil {
		return err
	}
	_, _, err := c.call(ctx, http.MethodGet, "wait?since=others", nil)
	return err
}

func (c *client) mustOnce(t testing.TB) {
	t.Helper()
	if err := c.once(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// work gives a machine two bindings with closed rounds, their files and a setting. Each time it is
// called with another word makes others.
func (m *machine) work(more ...string) {
	for i := range 2 {
		id := fmt.Sprintf("%s%s%d", m.name, strings.Join(more, ""), i)
		m.bind(id, id, 1, sent(1))
		m.closes(id, id, 1, "the report of "+id)
		m.finishes(id, 2)
	}
	m.set(config.Policy, fmt.Sprintf(`{"max_switches":%d}`, len(m.name)+len(more)))
}

// TestCutAtEveryRequestResumes cuts the connection at each request of an exchange in turn, on its
// way there and on its way back. Both daemons then start again, or stay up. The next exchange
// goes on, and at the end both machines have the same rows and files, each entry once.
func TestCutAtEveryRequestResumes(t *testing.T) {
	t.Parallel()
	for name, restart := range map[string]bool{"both start again": true, "both stay up": false} {
		for _, there := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, delivered %t", name, !there), func(t *testing.T) {
				t.Parallel()
				for n, reached := 0, true; reached; n++ {
					laptop, zen := newMachine(t, "laptop"), newMachine(t, "zen")
					laptop.joins(zen)
					laptop.work()
					c, w := connects(laptop, zen)
					c.mustOnce(t)
					laptop.work("more")
					zen.work("more")
					if restart {
						c, w = connects(laptop, zen)
					}
					w.seen, reached = nil, false
					cut := func(at int, _ string) bool {
						reached = reached || at == n
						return at == n
					}
					if there {
						w.before = cut
					} else {
						w.after = cut
					}
					err := c.once(t.Context())
					made := w.requests()
					if reached && !errors.Is(err, errAway) {
						t.Fatalf("cut at request %d: %v", n, err)
					}
					if restart {
						c, w = connects(laptop, zen)
					}
					w.before, w.after = nil, nil
					c.mustOnce(t)
					c.mustOnce(t)
					equal(laptop, zen)
					if !reached {
						// A request that is never made is never cut either.
						for _, what := range []string{"POST heads", "POST hash", "GET entries", "GET files", "POST entries", "PUT files", "GET wait"} {
							if !slices.Contains(made, what) {
								t.Fatalf("no %s among %v", what, made)
							}
						}
					}
					if n > 60 {
						t.Fatal("the exchange never ends")
					}
				}
			})
		}
	}
}

// TestLargeFileResumesPartWay cuts a file of several pieces after the second, in each direction.
// What had arrived is not sent again, also after both daemons started again.
func TestLargeFileResumesPartWay(t *testing.T) {
	t.Parallel()
	for what, giver := range map[string]int{"GET files": 1, "PUT files": 0} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			laptop, zen := newMachine(t, "laptop"), newMachine(t, "zen")
			laptop.joins(zen)
			large := strings.Repeat("0123456789abcdef", (3*pieceSize+16)/16)
			from := []*machine{laptop, zen}[giver]
			from.bind("b", "b", 1, sent(1))
			from.closes("b", "b", 1, large)
			from.finishes("b", 2)

			c, w := connects(laptop, zen)
			files := 0
			w.before = func(_ int, is string) bool {
				if is == what {
					files++
				}
				return files > 2
			}
			if err := c.once(t.Context()); !errors.Is(err, errAway) {
				t.Fatalf("the cut exchange = %v", err)
			}
			c, w = connects(laptop, zen)
			c.mustOnce(t)
			got := 0
			for _, is := range w.requests() {
				if is == what {
					got++
				}
			}
			if got != 2 {
				t.Errorf("%d pieces after the cut, want the 2 that were left of 4", got)
			}
			equal(laptop, zen)
		})
	}
}

// TestVersionMismatchSyncsNothingAndNamesTheOlder pins that two versions tell each other their
// number and no more, and that both remember it.
func TestVersionMismatchSyncsNothingAndNamesTheOlder(t *testing.T) {
	t.Parallel()
	laptop, zen := newMachine(t, "laptop"), newMachine(t, "zen")
	laptop.joins(zen)
	laptop.work()
	zen.work()
	c, w := connects(laptop, zen)
	c.version = 2
	w.change = func(_ string, r *http.Response) {
		var body bytes.Buffer
		if _, err := body.ReadFrom(r.Body); err != nil || strings.Contains(body.String(), `"list"`) {
			t.Errorf("the answer names lists: %s, %v", body.String(), err)
		}
		r.Body = http.NoBody
		r.Body = readCloser{bytes.NewReader(body.Bytes())}
	}
	before := [2][]string{laptop.everything(), zen.everything()}
	if err := c.once(t.Context()); !errors.Is(err, errVersion) {
		t.Fatalf("the exchange = %v, want errVersion", err)
	}
	if got := w.requests(); !slices.Equal(got, []string{"POST heads"}) {
		t.Errorf("the requests were %v", got)
	}
	if !slices.Equal(laptop.everything(), before[0]) || !slices.Equal(zen.everything(), before[1]) {
		t.Error("something was exchanged")
	}
	if a, b := laptop.peerRow(zen).Version, zen.peerRow(laptop).Version; a != 1 || b != 2 {
		t.Errorf("laptop remembers version %d of zen and zen %d of laptop, want 1 and 2", a, b)
	}
	c.version = 1
	w.change = nil
	c.mustOnce(t)
	equal(laptop, zen)
	if v := zen.peerRow(laptop).Version; v != 1 {
		t.Errorf("after the upgrade zen remembers version %d", v)
	}
}

type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }

// damage changes a stored file on the disk, or takes it away.
func (m *machine) damage(hash string, away bool) {
	m.t.Helper()
	found, err := filepath.Glob(filepath.Join(db.FilesDir(m.dir), hash[:2], hash+"*"))
	m.must(err)
	if len(found) == 0 {
		m.t.Fatalf("%s has no file %s", m.name, hash)
	}
	for _, path := range found {
		if away {
			m.must(os.Remove(path))
		} else {
			m.must(os.WriteFile(path, []byte("damaged"), 0o600))
		}
	}
}

func (m *machine) undamaged(hash string) bool {
	r, err := m.files.Open(hash)
	if err != nil {
		return false
	}
	_ = r.Close()
	return true
}

func (m *machine) wanted() []string {
	m.t.Helper()
	n, err := m.db.SyncNotes()
	m.must(err)
	return n.Wanted
}

// TestDamagedFileIsFetchedFromThePeer damages a file on either machine, or takes it away. The next
// exchange after it was noted brings it back from the other one.
func TestDamagedFileIsFetchedFromThePeer(t *testing.T) {
	t.Parallel()
	for _, away := range []bool{false, true} {
		t.Run(fmt.Sprintf("away %t", away), func(t *testing.T) {
			t.Parallel()
			laptop, zen := newMachine(t, "laptop"), newMachine(t, "zen")
			laptop.joins(zen)
			laptop.work()
			c, _ := connects(laptop, zen)
			c.mustOnce(t)
			files := laptop.saved()
			for i, m := range []*machine{laptop, zen} {
				m.damage(files[i], away)
				m.must(Want(m, files[i]))
			}
			c.mustOnce(t)
			for i, m := range []*machine{laptop, zen} {
				if !m.undamaged(files[i]) || len(m.wanted()) > 0 {
					t.Errorf("%s: the file is whole %t, and still wanted are %v", m.name, m.undamaged(files[i]), m.wanted())
				}
			}
		})
	}
}

// TestAFileNobodyHasDoesNotStopItsEntry sends rounds whose report is lost on the sender. The entry
// arrives, both note the file, and it is there on both once one of them has it again.
func TestAFileNobodyHasDoesNotStopItsEntry(t *testing.T) {
	t.Parallel()
	for name, sender := range map[string]int{"the one that connects": 0, "the other one": 1} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			laptop, zen := newMachine(t, "laptop"), newMachine(t, "zen")
			laptop.joins(zen)
			from := []*machine{laptop, zen}[sender]
			to := []*machine{zen, laptop}[sender]
			from.work()
			lost := from.saved()[0]
			contents, err := from.files.Open(lost)
			from.must(err)
			var text bytes.Buffer
			_, err = text.ReadFrom(contents)
			from.must(errors.Join(err, contents.Close()))
			from.damage(lost, false)

			c, _ := connects(laptop, zen)
			c.mustOnce(t)
			if got, err := changes.Heads(to.db); err != nil || !slices.Contains(got, from.own()) {
				t.Fatalf("the list did not arrive: %v, %v", got, err)
			}
			for _, m := range []*machine{laptop, zen} {
				if got := m.wanted(); !slices.Equal(got, []string{lost}) {
					t.Errorf("%s wants %v, want %s", m.name, got, lost)
				}
			}
			from.put(text.String())
			c, _ = connects(laptop, zen)
			c.mustOnce(t)
			if !to.undamaged(lost) || len(to.wanted()) > 0 {
				t.Errorf("the file did not come with the next connection; still wanted: %v", to.wanted())
			}
		})
	}
}

// TestANewMachineGetsEverything pairs a third machine with the one that has the others' lists. It
// gets both, more than one message holds, and what it wrote before reaches the first over the one
// in the middle.
func TestANewMachineGetsEverything(t *testing.T) {
	t.Parallel()
	laptop, zen, desk := newMachine(t, "laptop"), newMachine(t, "zen"), newMachine(t, "desk")
	laptop.joins(zen)
	laptop.work()
	zen.work()
	for i := range 300 {
		laptop.set(config.Policy, fmt.Sprintf(`{"max_switches":%d}`, i+1))
	}
	c, _ := connects(laptop, zen)
	c.mustOnce(t)
	equal(laptop, zen)

	desk.joins(zen)
	desk.work()
	n, w := connects(desk, zen)
	n.mustOnce(t)
	equal(desk, zen)
	pulls := 0
	for _, what := range w.requests() {
		if what == "GET entries" {
			pulls++
		}
	}
	if pulls < 3 {
		t.Errorf("%d requests for entries, want several for a list of over 300", pulls)
	}
	c.mustOnce(t)
	equal(laptop, zen, desk)
	who, err := Held(laptop.db, laptop.own().List, laptop.own().Number)
	if err != nil || !slices.Equal(who, []string{zen.id()}) {
		t.Errorf("Held = %v, %v, want zen, which is the one that laptop asks", who, err)
	}
	if who, err := Held(laptop.db, laptop.own().List, laptop.own().Number+1); err != nil || len(who) > 0 {
		t.Errorf("Held of an entry that is not there = %v, %v", who, err)
	}
}

// running keeps from connected to to until stop.
func running(t *testing.T, from *Exchange, w *wire, to string) (stop func()) {
	ctx, cancel := context.WithCancel(t.Context())
	over := make(chan struct{})
	go func() {
		defer close(over)
		from.Keep(ctx, to, w.send)
	}()
	stop = func() {
		cancel()
		<-over
	}
	t.Cleanup(stop)
	return stop
}

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !is(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not in time: %s", what)
		}
	}
}

func same(a, b *machine) func() bool {
	return func() bool {
		x, errX := changes.Heads(a.db)
		y, errY := changes.Heads(b.db)
		return errX == nil && errY == nil && slices.Equal(x, y)
	}
}

// TestAwayMachineCatchesUp loses the other machine for a while in which both work. It takes one
// try after another, further and further apart, and all is exchanged once it is back.
func TestAwayMachineCatchesUp(t *testing.T) {
	t.Parallel()
	laptop, zen := newMachine(t, "laptop"), newMachine(t, "zen")
	laptop.joins(zen)
	x := laptop.daemon()
	w := &wire{from: laptop.id(), to: zen.daemon()}
	running(t, x, w, zen.id())
	eventually(t, "the first exchange", same(laptop, zen))
	w.mu.Lock()
	w.before = func(int, string) bool { return true }
	w.mu.Unlock()
	laptop.work()
	zen.work()
	eventually(t, "a try that fails", func() bool {
		seen := w.requests()
		return len(seen) > 1 && seen[len(seen)-1] == "POST heads" && seen[len(seen)-2] == "POST heads"
	})
	if row := laptop.peerRow(zen); row.Error != "" {
		t.Errorf("a machine that is away is noted as %q", row.Error)
	}
	w.mu.Lock()
	w.before = nil
	w.mu.Unlock()
	eventually(t, "both to have the same again", same(laptop, zen))
	equal(laptop, zen)
}

func TestTheTriesForAMachineThatIsAwayGetRare(t *testing.T) {
	for failures, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 6: 32 * time.Second, 7: time.Minute, 5000: time.Minute} {
		if got := pauseAfter(failures); got < want || got > want+want/10 {
			t.Errorf("after %d failures it waits %s, want about %s", failures, got, want)
		}
	}
}

// changeOf answers with other JSON than the machine did.
func changeOf(what string, change func(map[string]any)) func(string, *http.Response) {
	return func(is string, r *http.Response) {
		if is != what {
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			panic(err)
		}
		change(body)
		raw, _ := json.Marshal(body)
		r.Body = readCloser{bytes.NewReader(raw)}
	}
}

// asks sends one request as laptop and returns the status.
func (w *wire) asks(t *testing.T, method, target string, in any) (int, string) {
	t.Helper()
	raw, isRaw := in.([]byte)
	if !isRaw && in != nil {
		raw, _ = json.Marshal(in)
	}
	r, err := w.send(t.Context(), method, base+target, raw)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	_, _ = body.ReadFrom(r.Body)
	return r.StatusCode, body.String()
}

func query(pairs ...string) string {
	v := url.Values{}
	for i := 0; i < len(pairs); i += 2 {
		v.Set(pairs[i], pairs[i+1])
	}
	return "?" + v.Encode()
}

func text(n int64) string { return strconv.FormatInt(n, 10) }
