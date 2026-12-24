package relevo

import (
	"context"
	"errors"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/view"
)

type pendingDelivery struct {
	member string
	idx    int
}

// collectPendingChainDeliveries finds the unconfirmed chain-level end
// deliveries a successful resume supersedes.
func collectPendingChainDeliveries(tx *store.Tx, c db.ChainRow) ([]pendingDelivery, error) {
	var out []pendingDelivery
	for _, member := range view.EndMembers(tx, c) {
		pending, err := tx.PendingForMasterMindThrough(member, 0)
		if err != nil {
			return nil, err
		}
		for _, p := range pending {
			if p.Entry.Kind == store.KindChain {
				out = append(out, pendingDelivery{member: member, idx: p.Idx})
			}
		}
	}
	return out, nil
}

func confirmPendingChainDeliveries(tx *store.Tx, deliveries []pendingDelivery) error {
	for _, d := range deliveries {
		if err := tx.ConfirmIndex(d.member, d.idx, "superseded by resume"); err != nil {
			return err
		}
	}
	return nil
}

type chainResumeSnapshot struct {
	origRow     db.ChainRow
	origMembers []db.ChainMemberRow
	swapped     map[string]store.Binding
	added       []string
}

func newChainResumeSnapshot(tx *store.Tx, row db.ChainRow) (*chainResumeSnapshot, error) {
	members, err := tx.ChainMembers(row.Name)
	if err != nil {
		return nil, err
	}
	return &chainResumeSnapshot{
		origRow:     row,
		origMembers: members,
		swapped:     make(map[string]store.Binding),
	}, nil
}

func (s *chainResumeSnapshot) recordSwapped(b store.Binding) {
	if _, ok := s.swapped[b.Name]; !ok {
		s.swapped[b.Name] = b
	}
}

func (s *chainResumeSnapshot) recordAdded(name string) {
	s.added = append(s.added, name)
}

// stopStarted stops what the resume's own send started for a member that restore removes
// or puts back: the record that names the process goes with that. It returns cause, with
// what could not be stopped.
func (s *chainResumeSnapshot) stopStarted(ctx context.Context, rt Runtime, tx *store.Tx, cause error) error {
	errs := []error{cause}
	stop := func(name string, was store.Endpoint) {
		now, err := tx.Load(name)
		if err != nil || handleOf(now.Builder) == handleOf(was) {
			return
		}
		if pid, err := stopProcess(ctx, rt, now, "undo"); err != nil {
			errs = append(errs, fmt.Errorf("stop pid %d of member %s: %w", pid, name, err))
		}
	}
	for _, name := range s.added {
		stop(name, store.Endpoint{})
	}
	for name, was := range s.swapped {
		stop(name, was.Builder)
	}
	return errors.Join(errs...)
}

// restore recovers the pre-resume state after writes began. Only written rows
// go back: the chain row, the member rows, and the member bindings. An added
// member's row is deleted on its own, never by deleting the chain, which
// would take the chain's check runs with it. The trace keeps the failed
// attempt's record.
func (s *chainResumeSnapshot) restore(tx *store.Tx, cause error) error {
	errs := []error{cause}
	if err := tx.ChainPut(s.origRow); err != nil {
		errs = append(errs, fmt.Errorf("restore chain put: %w", err))
	}
	for _, name := range s.added {
		if err := tx.ChainMemberDelete(s.origRow.Name, name); err != nil {
			errs = append(errs, fmt.Errorf("restore chain member %s: %w", name, err))
		}
		if err := tx.Delete(name); err != nil && !errors.Is(err, store.ErrNotFound) {
			errs = append(errs, fmt.Errorf("restore delete added member %s: %w", name, err))
		}
	}
	if err := tx.ChainMembersPut(s.origRow.Name, s.origMembers); err != nil {
		errs = append(errs, fmt.Errorf("restore chain members: %w", err))
	}
	for _, b := range s.swapped {
		if err := tx.Save(b); err != nil {
			errs = append(errs, fmt.Errorf("restore save swapped member %s: %w", b.Name, err))
		}
	}
	return errors.Join(errs...)
}
