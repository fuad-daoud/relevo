package client

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"time"

	"github.com/fuad-daoud/relevo/internal/remote"
)

// manifestDeadline bounds a small answer that may take the server a while: for a
// manifest it saves and hashes whatever of the round is not saved yet.
const manifestDeadline = 5 * time.Minute

func heldRoundPath(binding string, round int, rest string) string {
	return fmt.Sprintf("/v1/bindings/%s/rounds/%d/%s", url.PathEscape(binding), round, rest)
}

// Unconfirmed lists the closed rounds the server waits for this client to collect. A
// server that does not know the question waits for nothing.
func (c *Client) Unconfirmed(ctx context.Context, server string) ([]remote.UnconfirmedRound, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := getJSON[remote.UnconfirmedRounds](c, ctx, server, "/v1/unconfirmed", "decode unconfirmed rounds")
	if remote.Is404(err) {
		return nil, nil
	}
	return out.Rounds, err
}

// RoundManifest reads what is all of a round. binding is the server's record id.
func (c *Client) RoundManifest(ctx context.Context, server, binding string, round int) (remote.Manifest, error) {
	ctx, cancel := context.WithTimeout(ctx, manifestDeadline)
	defer cancel()
	return getJSON[remote.Manifest](c, ctx, server, heldRoundPath(binding, round, "manifest"), "decode manifest")
}

// RoundContent streams one of the round's files by its hash, from an offset on.
func (c *Client) RoundContent(ctx context.Context, server, binding string, round int, hash string, from int64) (io.ReadCloser, error) {
	return c.content(ctx, server, heldRoundPath(binding, round, "content/"+url.PathEscape(hash)), from)
}

func (c *Client) content(ctx context.Context, server, path string, from int64) (io.ReadCloser, error) {
	path += fmt.Sprintf("?from=%d", from)
	return retry(ctx, retryAttempts, retryBase, func(ctx context.Context) (io.ReadCloser, error) {
		resp, err := c.download(ctx, server, path)
		if err != nil {
			return nil, err
		}
		return resp.Body, nil
	})
}

// ConfirmRound tells the server that it need not keep the round any longer.
func (c *Client) ConfirmRound(ctx context.Context, server, binding string, round int, req remote.ConfirmRequest) error {
	ctx, cancel := context.WithTimeout(ctx, manifestDeadline)
	defer cancel()
	return post(c, ctx, server, heldRoundPath(binding, round, "ack"), req, "marshal confirmation")
}
