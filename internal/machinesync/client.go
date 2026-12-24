package machinesync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/db"
)

// sender sends one request that the other machine takes for one of this machine, and to that one
// alone.
type sender = func(ctx context.Context, method, target string, body []byte) (*http.Response, error)

// client is the side of an exchange that connects.
type client struct {
	*Exchange
	Deps
	*peer
	send sender
	// tried are the lost files that were asked for or offered over this connection already, up to
	// maxTried of them: the other machine names some.
	tried map[string]bool
}

// answerGrace is how much later than it promised an answer may come.
const answerGrace = 10 * time.Second

// maxPause is how often a machine that is away is looked for.
const maxPause = time.Minute

// Keep exchanges with a machine that this one connects to, and then waits for what is new on
// either side, until ctx ends.
func (x *Exchange) Keep(ctx context.Context, machine string, send sender) {
	c := &client{Exchange: x, peer: &peer{unsettled: true}, send: send, tried: map[string]bool{}}
	name := machine
	if names, nameErr := x.deps.DB.MachineNames(); nameErr == nil {
		name = called(names, machine)
	}
	said, failures := "", 0
	for {
		var err error
		if c.Deps, err = x.with(machine); err == nil {
			err = c.turn(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		pause := c.turnEvery
		if failures++; err == nil {
			failures = 0
		} else {
			pause = pauseAfter(failures)
			clear(c.tried)
		}
		// An exchange that was cut by a change on the way begins again at once, which is no news.
		if now := stateOf(err); now != said && (!errors.Is(err, errAgain) || failures > 2) {
			if said = now; err == nil {
				slog.Info("connected to another machine", "machine", name)
			} else {
				slog.Warn("nothing is exchanged with another machine", "machine", name, "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

// pauseAfter is 1, 2, 4 seconds and so on up to maxPause, and a little more, so that machines
// that lost one another at the same moment do not all come back at one.
func pauseAfter(failures int) time.Duration {
	pause := maxPause
	if failures < 7 {
		pause = time.Second << (failures - 1)
	}
	return pause + rand.N(pause/10)
}

// stateOf names what an exchange ended with, so that two errors of one kind are one state.
func stateOf(err error) string {
	for _, known := range []error{errAway, errVersion, ErrOldCopy, errClock, errRefused, errUnshown, errAgain, errThere, errBadAnswer} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return fmt.Sprint(err)
}

// turn is one exchange and the wait for the next.
func (c *client) turn(ctx context.Context) error {
	mine, theirs, err := c.exchange(ctx)
	if err != nil {
		return c.failed(ctx, err)
	}
	either, cancel := context.WithCancel(ctx)
	defer cancel()
	here := make(chan error, 1)
	go func() {
		here <- c.news(either, mine, c.lookEvery)
		cancel() // the other machine is not waited for any more
	}()
	// A connection that a sleep of one of the two cut says nothing for ever.
	held, over := context.WithTimeout(either, c.holdTime+answerGrace)
	_, _, err = c.call(held, http.MethodGet, "wait?since="+theirs, nil)
	over()
	waited := either.Err() == nil
	cancel()
	if err := <-here; err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	if !waited {
		return nil
	}
	return c.failed(ctx, err)
}

// failed notes why nothing is exchanged where the owner has to do something for it. A machine that
// is only away stays as it was.
func (c *client) failed(ctx context.Context, failed error) error {
	word, err := c.word(failed)
	if err != nil || word == "" || ctx.Err() != nil {
		return failed
	}
	return errors.Join(failed, c.save(c.peer, func(s *db.PeerSync) { s.Error = word }, nil))
}

// word is what PeerSync has for an error of an exchange, empty for one that passes. An old copy is
// one of the peer only where this machine's data is none.
func (d Deps) word(err error) (string, error) {
	switch {
	case errors.Is(err, ErrOldCopy):
		if mine, err := d.isOldCopy(); err != nil || mine {
			return "", err
		}
		return WordOldCopy, nil
	case errors.Is(err, errClock):
		return WordClock, nil
	case errors.Is(err, errRefused):
		return WordRefused, nil
	case errors.Is(err, errUnshown), errors.Is(err, errThere), errors.Is(err, errBadAnswer):
		return WordFailed, nil
	}
	return "", nil
}

// The words of db.PeerSync.Error.
const (
	WordOldCopy = "old copy"
	WordClock   = "clock"
	WordRefused = "refused"
	WordFailed  = "failed"
)

func (d Deps) isOldCopy() (bool, error) {
	notes, err := d.Peers.SyncNotes()
	if err != nil || notes.OldCopy != nil {
		return err == nil, err
	}
	return d.DB.KeyLost()
}

// call makes one request and returns the whole answer. Nothing is sent to a machine that was taken
// out meanwhile.
func (c *client) call(ctx context.Context, method, target string, body []byte) ([]byte, http.Header, error) {
	if err := c.trusted(); err != nil {
		return nil, nil, err
	}
	if len(body) > changes.MaxMessage {
		return nil, nil, fmt.Errorf("%s %s: a change is too large to be sent", method, target)
	}
	resp, err := c.send(ctx, method, base+target, body)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errAway, err)
	}
	defer func() { _ = resp.Body.Close() }() // it was read, or is not wanted
	raw, err := io.ReadAll(io.LimitReader(resp.Body, changes.MaxMessage+1))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errAway, err)
	}
	if len(raw) > changes.MaxMessage {
		return nil, nil, errBadAnswer
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return raw, resp.Header, nil
	case http.StatusServiceUnavailable:
		return nil, nil, errAway // it still reads what this machine sent before a cut
	}
	err = errorOf(raw)
	if errors.Is(err, errClock) {
		// The answer has the only word of what the clock there says.
		if there, dateErr := http.ParseTime(resp.Header.Get("Date")); dateErr == nil {
			err = errors.Join(err, c.save(c.peer, func(s *db.PeerSync) { s.Skew = there.Sub(c.Now()) }, nil))
		}
	}
	return nil, nil, err
}

// ask is call with texts in and out.
func (c *client) ask(ctx context.Context, method, target string, in, out any) error {
	var body []byte
	if in != nil {
		body, _ = json.Marshal(in) // texts, numbers and bytes always encode
	}
	raw, _, err := c.call(ctx, method, target, body)
	if err != nil {
		return err
	}
	if json.Unmarshal(raw, out) != nil {
		return errBadAnswer
	}
	return nil
}

// exchange gives the other machine everything that it has not, and gets what this one has not. It
// returns the digests of the lists here and there that it began with.
func (c *client) exchange(ctx context.Context) (mine, theirs string, err error) {
	here, answer, there, err := c.meet(ctx)
	if err != nil {
		return "", "", err
	}
	stopped, err := c.begin(there, c.hashThere(ctx), c.ownThere(ctx))
	if err == nil && answer.OldCopy {
		err = c.oldCopyOf(c.Peer)
	}
	if err != nil {
		return "", "", err
	}
	behind, err := c.behind(there, stopped)
	if err != nil {
		return "", "", err
	}
	if err := c.save(c.peer, func(s *db.PeerSync) {
		s.Version, s.Skew, s.Error, s.Behind = answer.Version, answer.Now.Sub(c.Now()), "", behind
	}, there); err != nil {
		return "", "", err
	}
	c.stopped = stopped
	if err := c.passes(ctx, there); err != nil {
		return "", "", err
	}
	if err := c.findLost(ctx, answer.Wanted); err != nil {
		return "", "", err
	}
	if err := c.settle(c.Deps, c.peer); err != nil {
		return "", "", err
	}
	if behind, err = c.behind(there, stopped); err != nil {
		return "", "", err
	}
	return digest(here), digest(there), c.save(c.peer, func(s *db.PeerSync) { s.SyncedAt, s.Behind = c.Now(), behind }, nil)
}

// meet tells the other machine what this one has, and what it misses to compare that.
func (c *client) meet(ctx context.Context) (here []changes.Head, answer lists, there []changes.Head, err error) {
	if here, err = changes.Heads(c.DB); err != nil {
		return nil, answer, nil, err
	}
	say := lists{Version: c.version, Heads: headsOf(here)}
	// Once for each thing it can miss, and once more where a list there grew meanwhile.
	for range 4 {
		say.Now, answer = c.Now(), lists{}
		if err := c.ask(ctx, http.MethodPost, "heads", say, &answer); err != nil {
			return nil, answer, nil, err
		}
		if answer.Version != c.version {
			err := c.save(c.peer, func(s *db.PeerSync) { s.Version, s.Skew, s.Error = answer.Version, answer.Now.Sub(c.Now()), "" }, nil)
			return nil, answer, nil, errors.Join(errVersion, err)
		}
		if there, err = headsFrom(answer.Heads); err != nil || !canBeLost(answer.Wanted) {
			return nil, answer, nil, errBadAnswer
		}
		switch answer.Ask {
		case "":
			return here, answer, there, nil
		case askHashes:
			say.Hashes, err = c.hashesAt(there)
		case askOwn:
			say.Own, say.Prev, err = c.lastOf(here)
		default:
			err = errBadAnswer
		}
		if err != nil {
			return nil, answer, nil, err
		}
	}
	return nil, answer, nil, errAgain
}

func (c *client) hashesAt(there []changes.Head) (out []head, err error) {
	for _, h := range there {
		hash, ok, err := c.DB.EntryHash(h.List, h.Number)
		if err != nil {
			return nil, err
		}
		at := head{List: h.List, Number: h.Number}
		if ok {
			at.Hash = hash[:]
		}
		out = append(out, at)
	}
	return out, nil
}

// lastOf is the last entry that this machine has of the other one's list, and the hash before it.
func (c *client) lastOf(here []changes.Head) (*line, []byte, error) {
	i := slices.IndexFunc(here, func(h changes.Head) bool { return h.Machine == c.Peer })
	if i < 0 {
		return nil, nil, errBadAnswer
	}
	es, err := c.DB.ListRead(here[i].List, here[i].Number-1, 1, 0)
	if err != nil || len(es) == 0 {
		return nil, nil, errors.Join(errAgain, err)
	}
	prev, _, err := c.DB.EntryHash(here[i].List, here[i].Number-1)
	last := lineOf(es[0])
	return &last, prev[:], err
}

func (c *client) hashThere(ctx context.Context) func(string, int64) ([32]byte, bool, error) {
	return func(list string, number int64) (hash [32]byte, ok bool, err error) {
		var out hashAt
		err = c.ask(ctx, http.MethodPost, "hash", place{List: list, Number: number}, &out)
		return hash, copy(hash[:], out.Hash) == len(hash), err
	}
}

func (c *client) ownThere(ctx context.Context) func(changes.Head) (changes.Entry, [32]byte, error) {
	return func(h changes.Head) (e changes.Entry, prev [32]byte, err error) {
		if h.Number > 1 {
			if prev, _, err = c.hashThere(ctx)(h.List, h.Number-1); err != nil {
				return e, prev, err
			}
		}
		es, err := c.entriesThere(ctx, h.List, h.Number-1)
		if err == nil && len(es) == 0 {
			err = errUnshown
		}
		if err != nil {
			return e, prev, err
		}
		return es[0], prev, nil
	}
}

func (c *client) entriesThere(ctx context.Context, list string, after int64) ([]changes.Entry, error) {
	var out batch
	if err := c.ask(ctx, http.MethodGet, "entries?"+url.Values{"list": {list}, "after": {strconv.FormatInt(after, 10)}}.Encode(), nil, &out); err != nil {
		return nil, err
	}
	es, err := entriesAfter(out.Entries, list, after)
	if err != nil {
		return nil, errBadAnswer
	}
	return es, nil
}
