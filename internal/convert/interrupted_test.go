package convert

import (
	"context"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// countdown is a context that ends after it was asked so many times whether it has.
// It notes from where in this package it was asked.
type countdown struct {
	context.Context
	open, end chan struct{}

	mu    sync.Mutex
	note  bool
	left  int
	asked int
	from  map[string]int // the first question at a line
}

func endsAfter(n int) *countdown {
	c := &countdown{Context: context.Background(), open: make(chan struct{}), end: make(chan struct{}), left: n, from: map[string]int{}}
	close(c.end)
	return c
}

func (c *countdown) Done() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.note {
		for _, at := range callers() {
			if _, ok := c.from[at]; !ok {
				c.from[at] = c.asked
			}
		}
	}
	c.asked++
	if c.asked > c.left {
		return c.end
	}
	return c.open
}

func (c *countdown) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.asked > c.left {
		return context.Canceled
	}
	return nil
}

// callers are the lines of this package on the stack.
func callers() (lines []string) {
	var pcs [64]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs[:])])
	for {
		f, more := frames.Next()
		if strings.Contains(f.Function, "internal/convert.") && !strings.HasSuffix(f.File, "_test.go") {
			lines = append(lines, filepath.Base(f.File)+":"+strconv.Itoa(f.Line))
		}
		if !more {
			return lines
		}
	}
}

// Whatever is read or written next when a conversion ends, the error must reach the
// caller: one that is swallowed leaves a table half read, and the stores marked as
// whole. It is ended once at every line that is on the stack when somebody asks.
func TestAnInterruptionAnywhereIsAnError(t *testing.T) {
	root := fixture(t, everything(t))
	run := func(t *testing.T, ctx context.Context) (string, error) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), ".stores")
		_, err := Into(ctx, Options{Root: root, Now: clock}, dir)
		return dir, err
	}
	whole := endsAfter(1 << 40)
	whole.note = true
	if _, err := run(t, whole); err != nil {
		t.Fatal(err)
	}
	if len(whole.from) < 100 {
		t.Errorf("it was asked from %d places only", len(whole.from))
	}
	tried := map[int]bool{}
	for place, n := range whole.from {
		if tried[n] {
			continue
		}
		tried[n] = true
		t.Run(place, func(t *testing.T) {
			t.Parallel()
			dir, err := run(t, endsAfter(n))
			switch {
			case err == nil:
				t.Error("nobody was told")
			case marked(t, dir) && !strings.Contains(err.Error(), "finish "):
				t.Errorf("the stores are marked as whole: %v", err)
			}
		})
	}
}
