package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"

	"github.com/fuad-daoud/relevo/internal/remote"
)

// ErrNoHistory reports a server whose relevo is too old to hand over its old rounds, or
// whose data was not converted yet.
var ErrNoHistory = errors.New("it does not know the question for old rounds: upgrade relevo there")

// History collects the rounds that a server, or another machine of the owner, held before
// its data was converted. The commits of a round come the way they do for a new one, and
// so only to the client that it was run for.
type History struct{ *Client }

// Unconfirmed lists the old rounds that nobody has confirmed, the oldest first.
func (h History) Unconfirmed(ctx context.Context, server string) ([]remote.UnconfirmedRound, error) {
	return remote.AllHistory(func(after remote.UnconfirmedRound) ([]remote.UnconfirmedRound, error) {
		ctx, cancel := context.WithTimeout(ctx, manifestDeadline)
		defer cancel()
		path := remote.HistoryPath + "?after="
		if after.Binding != "" {
			path += url.QueryEscape(fmt.Sprintf("%s/%d", after.Binding, after.Round))
		}
		out, err := getJSON[remote.UnconfirmedRounds](h.Client, ctx, server, path, "decode old rounds")
		if remote.Is404(err) {
			err = ErrNoHistory
		}
		return out.Rounds, err
	})
}

// RoundManifest reads what is all of an old round.
func (h History) RoundManifest(ctx context.Context, server, binding string, round int) (remote.Manifest, error) {
	ctx, cancel := context.WithTimeout(ctx, manifestDeadline)
	defer cancel()
	return getJSON[remote.Manifest](h.Client, ctx, server, remote.HistoryRoundPath(binding, round, "manifest"), "decode manifest")
}

// RoundContent streams one of an old round's files by its hash, from an offset on.
func (h History) RoundContent(ctx context.Context, server, binding string, round int, hash string, from int64) (io.ReadCloser, error) {
	return h.content(ctx, server, remote.HistoryRoundPath(binding, round, "content/"+url.PathEscape(hash)), from)
}

// ConfirmRound tells the server that all the machines that are to have an old round have it.
func (h History) ConfirmRound(ctx context.Context, server, binding string, round int, req remote.ConfirmRequest) error {
	ctx, cancel := context.WithTimeout(ctx, manifestDeadline)
	defer cancel()
	return post(h.Client, ctx, server, remote.HistoryRoundPath(binding, round, "held"), req, "marshal confirmation")
}
