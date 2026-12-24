package serve

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

var (
	// ErrNotRevoked refuses to give away the rounds of a client that may still come for
	// them.
	ErrNotRevoked = errors.New("the client is not revoked")
	// ErrClientRevoked refuses to give rounds to a client that can no longer ask.
	ErrClientRevoked = errors.New("the client is revoked")
	// ErrStillRunning refuses to give away what a process still writes to.
	ErrStillRunning = errors.New("something of the client still runs")
)

const waitOrUnbind = "wait for it, or take it off with relevo serve unbind --force"

// Reassigned is what one client got of another: the bindings, by the names they have now.
type Reassigned struct {
	Lost, Other Client
	Bindings    []string
	Rounds      int
}

// Reassign gives the rounds that lost has not collected to other, whose machine then
// collects them as its own. What lost still has on the live list is taken off it first,
// its work kept. It may be stopped anywhere and run again.
//
// A binding moves whole, with the rounds of it that lost has confirmed. Its commits stay
// in the repository of lost they are in, which goes when no binding needs it.
func Reassign(ctx context.Context, s *Server, lost, other string) (Reassigned, error) {
	from, to, err := s.reassignable(lost, other)
	out := Reassigned{Lost: from, Other: to}
	if err != nil {
		return out, err
	}
	rt, err := s.runtime(from.ID)
	if err != nil {
		return out, err
	}
	live, err := rt.Store.List()
	if err != nil {
		return out, err
	}
	for _, b := range live {
		if err := idle(rt, b); err != nil {
			return out, err
		}
	}
	for _, b := range live {
		if _, err := gcArchive(ctx, rt, from.ID, b, false); err != nil {
			return out, err
		}
	}
	next, err := s.runtime(to.ID)
	if err != nil {
		return out, err
	}
	// The clean-up goes by the clients' directories, and other may have none yet.
	if err := next.Store.WithLock(func(*store.Tx) error { return nil }); err != nil {
		return out, err
	}
	var moved []store.ArchivedBinding
	if err := rt.Store.WithLock(func(tx *store.Tx) (err error) {
		moved, err = tx.HandOver(string(to.ID), s.clients.LabelOf(from.ID))
		return err
	}); err != nil {
		return out, err
	}
	for _, held := range moved {
		out.Bindings = append(out.Bindings, held.Binding.Name)
		rounds, err := next.Store.ServedRounds(held.RecordID)
		if err != nil {
			return out, err
		}
		out.Rounds += len(slices.DeleteFunc(rounds, func(r db.ServedRound) bool { return r.ConfirmedAt != nil }))
	}
	return out, nil
}

// reassignable finds both clients, and refuses a pair whose rounds may not move.
func (s *Server) reassignable(lost, other string) (from, to Client, err error) {
	if from, err = s.resolveClient(lost); err != nil {
		return from, to, fmt.Errorf("%s: %w", lost, err)
	}
	if to, err = s.resolveClient(other); err != nil {
		return from, to, fmt.Errorf("%s: %w", other, err)
	}
	if from.RevokedAt.IsZero() {
		return from, to, fmt.Errorf("%s may still collect its rounds itself: %w", lost, ErrNotRevoked)
	}
	if !to.RevokedAt.IsZero() {
		return from, to, fmt.Errorf("%s cannot collect anything: %w", other, ErrClientRevoked)
	}
	return from, to, nil
}

func (s *Server) resolveClient(who string) (Client, error) {
	id, err := s.resolveOwner(who)
	if err != nil {
		return Client{}, err
	}
	clients := s.clients.List()
	i := slices.IndexFunc(clients, func(c Client) bool { return c.ID == id })
	if i < 0 {
		return Client{}, ErrNoSuchClient
	}
	return clients[i], nil
}

// idle refuses a binding that something still works on, or that a running chain is about
// to go on with.
func idle(rt relevo.Runtime, b store.Binding) error {
	if err := chain.RefuseRunningMemberStore(rt.Store, b.Name); errors.Is(err, chain.ErrRunningMember) {
		// Its own words name a command that only the client could give.
		return fmt.Errorf("%s belongs to a running chain; wait until the chain ends: %w", b.Name, ErrStillRunning)
	} else if err != nil {
		return err
	}
	entries, err := rt.Store.ReadLog(b.Name)
	if err != nil {
		return err
	}
	var running []store.Runner
	if err := rt.Store.WithLock(func(tx *store.Tx) (err error) {
		running, err = tx.RunnersRunning(b.Name)
		return err
	}); err != nil {
		return err
	}
	switch state := remote.RoundStateOf(b, entries); {
	case state == remote.RoundRunning, state == remote.RoundQueued:
		return fmt.Errorf("round %d of %s is %s; %s: %w", b.Round, b.Name, state, waitOrUnbind, ErrStillRunning)
	case len(running) > 0:
		return fmt.Errorf("the %s of %s runs; %s: %w", running[0].Part, b.Name, waitOrUnbind, ErrStillRunning)
	}
	return nil
}
