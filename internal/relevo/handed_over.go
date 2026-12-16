package relevo

import (
	"context"
	"errors"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/store"
)

// closeHandedOver closes a binding another machine writes, which is what done
// and unbind both mean for one: it leaves this machine's list. Its record is the
// other machine's and its worktree here may hold work, so neither is touched. It
// returns the machine that writes it, or loadErr when there is nothing to close.
func closeHandedOver(rt Runtime, name string, loadErr error) (string, error) {
	var gone *store.HandedOverError
	if !errors.As(loadErr, &gone) || gone.Kind == "" {
		return "", loadErr
	}
	if err := rt.Store.ForgetLeft(name); err != nil {
		return "", err
	}
	return gone.Who(), nil
}

// memberGone reports a chain member this machine has no part in any more: its
// record was removed, or another machine writes it. No round of it will ever
// close here, so a chain ends and is released without it. A read failure is
// neither, and stays an error.
func memberGone(err error) bool {
	return errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrHandedOver)
}

// memberGoneReason is the reason a chain halts on a gone member.
func memberGoneReason(name string, err error) string {
	reason := fmt.Sprintf("member %s gone", name)
	var away *store.HandedOverError
	if errors.As(err, &away) {
		reason += fmt.Sprintf(": %s writes it", away.Who())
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
	return res, err == nil && res.WrittenBy == "", err
}

func handedOverClosedText(name, who string) string {
	return fmt.Sprintf("%s is off this machine's list; %s writes it, and its history and files here are untouched", name, who)
}
