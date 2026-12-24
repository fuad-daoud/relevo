package mcp

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// blockedWrite is a client that takes the first progress of a wait and is slow with the next.
type blockedWrite struct {
	mu    sync.Mutex
	seen  int
	write func()
}

func (w *blockedWrite) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "notifications/progress") {
		w.mu.Lock()
		w.seen++
		second := w.seen == 2
		w.mu.Unlock()
		if second {
			w.write()
		}
	}
	return len(p), nil
}

// TestServeEndsAfterItsWaits pins that nothing of a wait goes on once Serve has returned: its
// caller closes what the wait reads and writes. The client goes away while the wait is on,
// in the wait itself and in the progress beside it.
func TestServeEndsAfterItsWaits(t *testing.T) {
	t.Parallel()
	for _, where := range []string{"the wait", "its progress"} {
		t.Run(where, func(t *testing.T) {
			t.Parallel()
			in, client := io.Pipe()
			returned := make(chan struct{})
			outlived := make(chan bool, 1)
			// goAway closes the client's end, and reports whether Serve returned while its
			// caller was still at work. A Serve that waits for it costs the whole time.
			goAway := func() {
				_ = client.Close()
				select {
				case <-returned:
					outlived <- true
				case <-time.After(200 * time.Millisecond):
					outlived <- false
				}
			}
			out := &blockedWrite{write: func() {}}
			wait := goAway
			if where == "its progress" {
				out.write, wait = goAway, func() {}
			}
			srv := &Server{Version: "test", Mode: ModeTools, ProgressInterval: time.Millisecond, Verbs: &fakeVerbs{
				waitFn: func(ctx context.Context, _ string, _ WaitArgs) (any, error) {
					wait()
					select {
					case <-ctx.Done():
					case <-returned:
					}
					return nil, ctx.Err()
				},
			}}
			go func() {
				_, _ = io.WriteString(client, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait","arguments":{"name":"webshop"},"_meta":{"progressToken":"p"}}}`+"\n")
			}()
			if err := srv.Serve(context.Background(), in, out); err != nil {
				t.Errorf("Serve: %v", err)
			}
			close(returned)
			if <-outlived {
				t.Errorf("Serve returned while %s went on", where)
			}
		})
	}
}
