package machinesync

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/filestore"
)

// passes goes through the lists until none of them moves any more: one can wait for what another
// says, such as which machine it is of. The other machine's own list comes first, because it says
// up to where those of machines that were taken out go.
func (c *client) passes(ctx context.Context, there []changes.Head) error {
	there = slices.Clone(there)
	if i := slices.IndexFunc(there, func(h changes.Head) bool { return h.Machine == c.Peer }); i > 0 {
		there[0], there[i] = there[i], there[0]
	}
	has := map[string]int64{}
	for _, h := range there {
		has[h.List] = h.Number
	}
	for moved := true; moved; {
		moved = false
		for _, h := range there {
			if h.Machine == c.DB.Machine() || slices.Contains(c.stopped, h.List) {
				continue
			}
			got, err := c.pull(ctx, h)
			if err != nil {
				return err
			}
			moved = moved || got
		}
		here, err := changes.Heads(c.DB)
		if err != nil {
			return err
		}
		for _, h := range here {
			if h.Machine == c.Peer || slices.Contains(c.stopped, h.List) || h.Number <= has[h.List] {
				continue
			}
			now, err := c.push(ctx, h, has[h.List])
			if err != nil {
				return err
			}
			moved, has[h.List] = moved || now > has[h.List], now
		}
	}
	return nil
}

// pull stores what the other machine has of a list. How far it is here is read off the list each
// time, so a cut anywhere goes on from the last entry that was stored.
func (c *client) pull(ctx context.Context, h changes.Head) (moved bool, err error) {
	for {
		here, _, err := c.DB.ListOf(h.List)
		if err != nil || here.Number >= h.Number {
			return moved, err
		}
		es, err := c.entriesThere(ctx, h.List, here.Number)
		if err != nil || len(es) == 0 {
			return moved, err
		}
		for _, e := range es {
			if err := ctx.Err(); err != nil {
				return moved, err
			}
			state, err := c.pullOne(ctx, e)
			if errors.Is(err, ErrForked) {
				err = errAgain // the look at the lists that comes next stops this one
			}
			if err != nil || state == Refused || state == Gap {
				return moved, err
			}
			moved = true
		}
	}
}

func (c *client) pullOne(ctx context.Context, e changes.Entry) (State, error) {
	var gone []string
	c.unsettled = true
	for {
		out, err := c.take(c.Deps, e, gone)
		if err != nil || out.State != NeedsFiles {
			return out.State, err
		}
		for _, hash := range out.Files {
			err := c.fetch(ctx, hash, place{List: e.List, Number: e.Number})
			if errors.Is(err, errGone) {
				gone = append(gone, hash)
			} else if err != nil {
				return "", err
			}
		}
	}
}

// fetch gets the rest of a file, piece by piece.
func (c *client) fetch(ctx context.Context, hash string, at place) error {
	size := int64(math.MaxInt64) // until the first answer names it
	for {
		p, err := c.Files.Partial(hash, size)
		if err != nil {
			return err
		}
		done, total, err := c.fetchPiece(ctx, p, hash, at, size)
		_ = p.Close() // what it holds was written, and the hash is checked at the end
		if err != nil || done {
			return err
		}
		size = total
	}
}

func (c *client) fetchPiece(ctx context.Context, p *filestore.Partial, hash string, at place, size int64) (done bool, total int64, err error) {
	from := p.Offset()
	contents, header, err := c.call(ctx, http.MethodGet, "files/"+hash+"?"+url.Values{
		"from": {strconv.FormatInt(from, 10)}, "list": {at.List}, "number": {strconv.FormatInt(at.Number, 10)},
	}.Encode(), nil)
	if err != nil {
		return false, 0, err
	}
	total, err = strconv.ParseInt(header.Get(sizeHeader), 10, 64)
	if err != nil || total < 0 || size != math.MaxInt64 && size != total || len(contents) == 0 && from < total {
		return false, 0, errBadAnswer
	}
	if from > total {
		return false, total, nil // what is here is not of that file, and opening it again drops it
	}
	if int64(len(contents)) > total-from {
		return false, 0, errBadAnswer
	}
	if _, err := p.Write(contents); err != nil {
		return false, 0, err
	}
	if p.Offset() < total {
		return false, total, nil
	}
	if err := c.store(p, hash); errors.Is(err, filestore.ErrWrongContents) {
		return false, 0, errBadAnswer
	} else if err != nil {
		return false, 0, err
	}
	return true, total, nil
}

// push gives the other machine a list from a number on, and returns how far it has it then.
func (c *client) push(ctx context.Context, h changes.Head, has int64) (int64, error) {
	var gone []string
	given := map[string]bool{}
	for has < h.Number {
		es, err := changes.Batch(c.DB, h.List, has)
		if err != nil || len(es) == 0 {
			return has, err
		}
		var out taken
		if err := c.ask(ctx, http.MethodPost, "entries", batch{List: h.List, Entries: linesOf(es), Gone: gone}, &out); err != nil {
			return has, err
		}
		if out.Number < has {
			return has, errAgain
		}
		for _, n := range out.Needs {
			named := slices.ContainsFunc(es, func(e changes.Entry) bool { return slices.Contains(e.Files, n.Hash) })
			if !named || given[n.Hash] {
				return has, errBadAnswer
			}
			given[n.Hash] = true
			if sent, err := c.give(ctx, n); err != nil {
				return has, err
			} else if !sent {
				gone = append(gone, n.Hash)
			}
		}
		if out.Number == has && len(out.Needs) == 0 {
			return has, nil // the log there says why it does not take the next one
		}
		has = out.Number
	}
	return has, nil
}

// give sends the rest of a file. sent is false for one that has no whole copy here either.
func (c *client) give(ctx context.Context, n need) (sent bool, err error) {
	at := n.Offset
	for range 2 {
		r, size, err := c.Files.OpenAt(n.Hash, max(0, at))
		if notFound(err) {
			return false, Want(c.Peers, n.Hash)
		}
		if err != nil {
			return false, err
		}
		done, there, err := c.givePieces(ctx, r, n.Hash, at, size)
		_ = r.Close() // only read
		if err != nil || done {
			return done, err
		}
		at = there // another connection sent some of it, or what was there was not of this file
	}
	return false, errAgain
}

func (c *client) givePieces(ctx context.Context, r io.Reader, hash string, at, size int64) (done bool, there int64, err error) {
	for {
		contents, err := io.ReadAll(io.LimitReader(r, pieceSize))
		if err != nil {
			return false, 0, err
		}
		raw, _, err := c.call(ctx, http.MethodPut, "files/"+hash+"?"+url.Values{
			"from": {strconv.FormatInt(at, 10)}, "size": {strconv.FormatInt(size, 10)},
		}.Encode(), contents)
		if err != nil {
			return false, 0, err
		}
		var out put
		if json.Unmarshal(raw, &out) != nil || out.Offset < 0 {
			return false, 0, errBadAnswer
		}
		if at += int64(len(contents)); out.Done || out.Offset != at {
			return out.Done, out.Offset, nil
		}
		if len(contents) == 0 {
			return false, 0, errBadAnswer
		}
	}
}

// findLost looks on the other machine for the files that were lost here, and gives it those it
// lost, each once for a connection that names no more than maxTried.
func (c *client) findLost(ctx context.Context, there []need) error {
	notes, err := c.Peers.SyncNotes()
	if err != nil {
		return err
	}
	for _, hash := range notes.Wanted {
		at, ok, err := c.untried(ctx, "get "+hash, hash)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := c.fetch(ctx, hash, at); err != nil && !errors.Is(err, errGone) && !errors.Is(err, errNotFound) {
			return err
		}
	}
	for _, n := range there {
		if _, ok, err := c.untried(ctx, "put "+n.Hash, n.Hash); err != nil || !ok {
			if err != nil {
				return err
			}
			continue
		}
		if _, err := c.give(ctx, n); err != nil {
			return err
		}
	}
	return nil
}

func (c *client) untried(ctx context.Context, what, hash string) (at place, ok bool, err error) {
	if err := ctx.Err(); err != nil || c.tried[what] {
		return at, false, err
	}
	if len(c.tried) == maxTried {
		clear(c.tried)
	}
	c.tried[what] = true
	return c.namedIn(hash, c.stopped)
}
