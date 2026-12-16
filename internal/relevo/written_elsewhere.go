package relevo

import (
	"context"
	"errors"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/store"
)

// memberGone reports a chain member this machine has no part in any more: its
// record was removed, or another machine writes it. No round of it will ever
// close here, so a chain ends and is released without it. A read failure is
// neither, and stays an error.
func memberGone(err error) bool {
	return errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrWrittenElsewhere)
}

// memberGoneReason is the reason a chain halts on a gone member.
func memberGoneReason(name string, err error) string {
	reason := fmt.Sprintf("member %s gone", name)
	var foreign *store.WrittenElsewhereError
	if errors.As(err, &foreign) {
		reason += fmt.Sprintf(": %s writes it", foreign.Who())
	}
	return reason
}

// doneMember releases one member of a chain that is closing. ok is false for a
// member this machine has no part in, which names no worktree or branch of the
// chain's.
func doneMember(ctx context.Context, rt Runtime, name string) (res DoneResult, ok bool, err error) {
	res, err = Done(ctx, rt, name)
	if memberGone(err) {
		return DoneResult{}, false, nil
	}
	return res, err == nil, err
}
