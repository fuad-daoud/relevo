package machinesync

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/db"
)

// errAsk is what the look at the lists of a peer misses, which has to be asked of it.
type errAsk string

func (e errAsk) Error() string { return "the other machine has to say more: " + string(e) }

// piece is a part of a file, with the size of the whole.
type piece struct {
	contents []byte
	size     int64
}

// Answer answers a request of a peer. The caller has checked that the request is of that machine,
// which is still a peer, and has bounded and read its body.
func (x *Exchange) Answer(machine string, w http.ResponseWriter, r *http.Request) {
	answer, err := x.answer(machine, r)
	status := http.StatusOK
	if err != nil {
		var body any
		if status, body = refusalOf(err); status == http.StatusInternalServerError && r.Context().Err() == nil {
			slog.Error("a request of another machine failed", "machine", machine, "request", r.Method+" "+r.URL.Path, "error", err)
		}
		answer = body
	}
	if p, ok := answer.(piece); ok {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set(sizeHeader, strconv.FormatInt(p.size, 10))
		_, _ = w.Write(p.contents) // who hung up asks again
		return
	}
	raw, _ := json.Marshal(answer) // texts, numbers and bytes always encode
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw) // who hung up asks again
}

// request is one request of a peer at work.
type request struct {
	*Exchange
	Deps
	*peer
	r     *http.Request
	query url.Values
}

func (x *Exchange) answer(machine string, r *http.Request) (any, error) {
	d, err := x.with(machine)
	if err != nil {
		return nil, err
	}
	p := x.peerOf(machine)
	q := request{Exchange: x, Deps: d, peer: p, r: r, query: r.URL.Query()}
	path, known := strings.CutPrefix(r.URL.Path, base)
	if !known {
		return nil, errNotFound
	}
	what := r.Method + " " + path
	if what == "GET wait" {
		return q.wait()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch what {
	case "POST heads":
		return q.compare()
	case "POST hash":
		return q.hash()
	case "GET entries":
		return q.entries()
	case "POST entries":
		return q.receive()
	}
	hash, isFile := strings.CutPrefix(path, "files/")
	switch {
	case isFile && r.Method == http.MethodGet:
		return q.sendPiece(hash)
	case isFile && r.Method == http.MethodPut:
		return q.storePiece(hash)
	}
	return nil, errNotFound
}

func (q *request) body(into any) error {
	raw, err := io.ReadAll(q.r.Body)
	if err != nil || json.Unmarshal(raw, into) != nil {
		return errMalformed
	}
	return nil
}

// number is a number of the query, which is never below zero.
func (q *request) number(name string) (int64, error) {
	n, err := strconv.ParseInt(q.query.Get(name), 10, 64)
	if err != nil || n < 0 {
		return 0, errMalformed
	}
	return n, nil
}

// compare begins an exchange. What the one before it allowed is over.
func (q *request) compare() (any, error) {
	q.compared, q.stopped, q.asked = false, nil, map[string]bool{}
	var in lists
	if err := q.body(&in); err != nil {
		return nil, err
	}
	out := lists{Version: q.version, Now: q.Now()}
	skew := in.Now.Sub(out.Now)
	if in.Version != q.version {
		return out, q.save(q.peer, func(s *db.PeerSync) { s.Version, s.Skew, s.Error = in.Version, skew, "" }, nil)
	}
	theirs, err := headsFrom(in.Heads)
	if err != nil {
		return nil, err
	}
	mine, err := changes.Heads(q.DB)
	if err != nil {
		return nil, err
	}
	out.Heads = headsOf(mine)
	word := ""
	stopped, err := q.begin(theirs, in.hashOf, in.ownEntry)
	var ask errAsk
	switch {
	case errors.As(err, &ask):
		out.Ask = string(ask)
		return out, nil
	case errors.Is(err, ErrOldCopy):
		out.OldCopy = true
	case errors.Is(err, errUnshown):
		slog.Warn("nothing is exchanged with another machine", "machine", q.Peer, "error", err)
		return nil, errMalformed
	case err != nil:
		return nil, err
	}
	if word, err = q.word(err); err != nil {
		return nil, err
	}
	behind, err := q.behind(theirs, stopped)
	if err != nil {
		return nil, err
	}
	if err := q.save(q.peer, func(s *db.PeerSync) {
		s.Version, s.Skew, s.Error, s.Behind = in.Version, skew, word, behind
	}, theirs); err != nil || out.OldCopy {
		return out, err
	}
	notes, err := q.Peers.SyncNotes()
	if err != nil {
		return nil, err
	}
	if out.Wanted, err = q.ask(notes.Wanted); err != nil {
		return nil, err
	}
	q.compared, q.stopped, q.theirs = true, stopped, theirs
	return out, nil
}

// ask lets the peer put these files.
func (q *request) ask(hashes []string) ([]need, error) {
	if len(q.asked) > maxAsked {
		return nil, errAgain
	}
	for _, hash := range hashes {
		q.asked[hash] = true
	}
	return q.needs(hashes)
}

// hashOf is what Compare asks of the machine that sent these lists.
func (l lists) hashOf(list string, number int64) (hash [32]byte, ok bool, err error) {
	for _, h := range l.Hashes {
		if h.List == list && h.Number == number {
			ok = copy(hash[:], h.Hash) == len(hash)
			return hash, ok, nil
		}
	}
	return hash, false, errAsk(askHashes)
}

func (l lists) ownEntry(changes.Head) (e changes.Entry, prev [32]byte, err error) {
	if l.Own == nil {
		return e, prev, errAsk(askOwn)
	}
	copy(prev[:], l.Prev)
	e, err = l.Own.entry()
	return e, prev, err
}

func (q *request) hash() (any, error) {
	var at place
	if err := q.body(&at); err != nil {
		return nil, err
	}
	hash, ok, err := q.DB.EntryHash(at.List, at.Number)
	if err != nil || !ok {
		return hashAt{}, err
	}
	return hashAt{Hash: hash[:]}, nil
}

// readable returns errAgain unless the exchange has begun and this list is part of it.
func (q *request) readable(list string) error {
	if !q.compared || slices.Contains(q.stopped, list) {
		return errAgain
	}
	return nil
}

// entries gives a part of a list. The machine that made a list gets it also before the exchange
// has begun: with it this machine shows that it has more of it.
func (q *request) entries() (any, error) {
	after, err := q.number("after")
	if err != nil {
		return nil, err
	}
	list := q.query.Get("list")
	l, _, err := q.DB.ListOf(list)
	if err != nil {
		return nil, err
	}
	if l.Machine != q.Peer {
		if err := q.readable(list); err != nil {
			return nil, err
		}
	}
	es, err := changes.Batch(q.DB, list, after)
	return batch{Entries: linesOf(es)}, err
}

// receive stores entries one by one, up to the first that it cannot.
func (q *request) receive() (any, error) {
	var in batch
	if err := q.body(&in); err != nil {
		return nil, err
	}
	if err := q.readable(in.List); err != nil {
		return nil, err
	}
	if len(in.Entries) == 0 {
		return nil, errMalformed
	}
	es, err := entriesAfter(in.Entries, in.List, in.Entries[0].Number-1)
	if err != nil {
		return nil, err
	}
	var out taken
	for i, e := range es {
		if q.r.Context().Err() != nil {
			// This daemon stops, or the peer hung up. Neither is a failure the peer is to tell of.
			return nil, errAgain
		}
		q.unsettled = true
		got, err := q.take(q.Deps, e, in.Gone)
		if errors.Is(err, ErrForked) || errors.Is(err, ErrOldCopy) {
			return nil, errAgain // the look at the lists that comes next finds which
		}
		if err != nil {
			return nil, err
		}
		if got.State == NeedsFiles {
			missing, err := q.missingOf(es[i:], in.Gone)
			if err != nil {
				return nil, err
			}
			if out.Needs, err = q.ask(missing); err != nil {
				return nil, err
			}
		}
		if got.State == NeedsFiles || got.State == Refused || got.State == Gap {
			break
		}
	}
	l, _, err := q.DB.ListOf(in.List)
	out.Number = l.Number
	return out, err
}

// missingOf returns every file that these entries name and that is not here, so that the sender
// does not have to send the entries once for each.
func (d Deps) missingOf(es []changes.Entry, gone []string) (out []string, err error) {
	for _, e := range es {
		r := receiver{Deps: d, e: e, gone: append(gone, out...)}
		missing, err := r.missing()
		if err != nil {
			return nil, err
		}
		out = append(out, missing...)
	}
	return out, nil
}

// sendPiece gives a part of a file that an entry names which the peer may read.
func (q *request) sendPiece(hash string) (any, error) {
	from, err := q.number("from")
	if err != nil {
		return nil, err
	}
	number, err := q.number("number")
	if err != nil || number == 0 {
		return nil, errMalformed
	}
	list := q.query.Get("list")
	if err := q.readable(list); err != nil {
		return nil, err
	}
	es, err := q.DB.ListRead(list, number-1, 1, 0)
	if err != nil {
		return nil, err
	}
	if len(es) == 0 || es[0].Number != number || !slices.Contains(es[0].Files, hash) {
		return nil, errNotFound
	}
	r, size, err := q.Files.OpenAt(hash, from)
	if notFound(err) {
		return nil, errors.Join(errGone, Want(q.Peers, hash))
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }() // only read
	contents, err := io.ReadAll(io.LimitReader(r, pieceSize))
	return piece{contents: contents, size: size}, err
}

// storePiece takes the next part of a file that this machine asked for.
func (q *request) storePiece(hash string) (any, error) {
	from, err := q.number("from")
	if err != nil {
		return nil, err
	}
	size, err := q.number("size")
	if err != nil {
		return nil, err
	}
	if !q.compared || !q.asked[hash] {
		return nil, errAgain
	}
	contents, err := io.ReadAll(q.r.Body)
	if err != nil || len(contents) > pieceSize {
		return nil, errMalformed
	}
	p, err := q.Files.Partial(hash, size)
	if err != nil {
		return nil, err
	}
	defer func() { _ = p.Close() }() // what it holds was written, and the hash is checked at the end
	if p.Offset() != from {
		return put{Offset: p.Offset()}, nil
	}
	if _, err := p.Write(contents); err != nil {
		return nil, wrongContents(err)
	}
	if p.Offset() < size {
		return put{Offset: p.Offset()}, nil
	}
	if err := q.store(p, hash); err != nil {
		return nil, wrongContents(err)
	}
	delete(q.asked, hash)
	return put{Offset: size, Done: true}, nil
}

// wait holds the request until the lists here are not those the peer knows. The peer asks for it
// when it has nothing left to give or to get, so what it gave is applied first.
func (q *request) wait() (any, error) {
	ctx, cancel := context.WithTimeout(q.r.Context(), q.holdTime)
	defer cancel()
	if err := q.settled(cancel); err != nil {
		return nil, err
	}
	err := q.news(ctx, q.query.Get("since"), q.lookEvery)
	if err != nil && ctx.Err() == nil {
		return nil, err
	}
	// It can have been taken out since it asked.
	if err := q.trusted(); err != nil {
		return nil, err
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		// Two copies of one machine can both wait. A failure has each come back later and later,
		// where an answer would have them end each other's wait without a pause.
		return nil, errAgain
	}
	return struct{}{}, nil
}

func (q *request) settled(endWait func()) error {
	q.peer.mu.Lock()
	defer q.peer.mu.Unlock()
	if !q.compared {
		return errAgain
	}
	if q.endWait != nil {
		q.endWait()
	}
	q.endWait = endWait
	if err := q.settle(q.Deps, q.peer); err != nil {
		return err
	}
	behind, err := q.behind(q.theirs, q.stopped)
	if err != nil {
		return err
	}
	return q.save(q.peer, func(s *db.PeerSync) { s.SyncedAt, s.Behind = q.Now(), behind }, nil)
}
