package relevo

import (
	"context"
	"errors"

	"github.com/fuad-daoud/relevo/internal/store"
)

// memberGone reports a chain member that is not on the live list any more. No round
// of it will ever close here, so a chain ends and is released without it. A read
// failure is not that, and stays an error.
func memberGone(err error) bool { return errors.Is(err, store.ErrNotFound) }

// doneMember releases one member of a chain that is closing. ok is false for a
// member that is gone, which names no worktree or branch of the chain's.
func doneMember(ctx context.Context, rt Runtime, name string) (res DoneResult, ok bool, err error) {
	res, err = Done(ctx, rt, name)
	if memberGone(err) {
		return DoneResult{}, false, nil
	}
	return res, err == nil, err
}
