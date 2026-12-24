package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

// roundFileDeadline is how long a download may go without a byte, and how long the
// server may take to begin it. There is no limit on the whole: a round's files have
// any size and the line any speed. It is a variable so a test can shorten it.
var roundFileDeadline = 2 * time.Minute

// download is a GET whose body ends with an error when the line goes quiet.
func (c *Client) download(ctx context.Context, server, path string) (*http.Response, error) {
	ctx, cancel := context.WithCancel(ctx)
	body := &stallBody{cancel: cancel}
	body.quiet = time.AfterFunc(roundFileDeadline, func() {
		body.stalled.Store(true)
		cancel()
	})
	resp, err := c.do(ctx, server, "GET", path, nil, nil, "")
	if err != nil {
		body.quiet.Stop()
		cancel()
		return nil, err
	}
	body.quiet.Reset(roundFileDeadline)
	body.ReadCloser, resp.Body = resp.Body, body
	return resp, nil
}

// stallBody is a response body that has to keep moving. Closing it stops its timer.
type stallBody struct {
	io.ReadCloser
	cancel  context.CancelFunc
	quiet   *time.Timer
	stalled atomic.Bool
}

func (b *stallBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.quiet.Reset(roundFileDeadline)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		if b.stalled.Load() {
			err = fmt.Errorf("no data for %s", roundFileDeadline)
		}
		err = fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	return n, err
}

func (b *stallBody) Close() error {
	b.quiet.Stop()
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}
