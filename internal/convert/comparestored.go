package convert

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"runtime"
	"sync"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
)

// storedFiles opens every file a row names and hashes what it unpacks to. A file no
// row names is a body without a place.
func (c *comparer) storedFiles(want map[string]int64) error {
	c.progress("reading the saved files")
	store := filestore.At(db.FilesDir(c.dir))
	there := map[string]bool{}
	if err := store.Walk(func(hash string, _ int64) error { there[hash] = true; return nil }); err != nil {
		return err
	}
	for hash := range there {
		if _, ok := want[hash]; !ok {
			c.differ("files", hash, "", "no row names it")
		}
	}
	jobs := newCrew()
	for hash, size := range want {
		if err := jobs.run(0, func() error {
			if what := readBack(store, hash, size); what != "" {
				c.differ("files", hash, "", what)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return jobs.wait()
}

// readBack says what is wrong with a stored file, "" when nothing is.
func readBack(store *filestore.Store, hash string, size int64) string {
	r, err := store.Open(hash)
	if errors.Is(err, filestore.ErrMissing) {
		return whatMissing
	}
	if err != nil {
		return "cannot be read: " + err.Error()
	}
	defer func() { _ = r.Close() }() // it was only read
	sum := sha256.New()
	n, err := io.Copy(sum, r)
	switch {
	case err != nil:
		return "cannot be read: " + err.Error()
	case hex.EncodeToString(sum.Sum(nil)) != hash:
		return "holds something else"
	case n != size:
		return "is not as long as its row says"
	}
	return ""
}

// crew does work on every processor, and keeps what waits for it small.
type crew struct {
	slots chan struct{}
	wg    sync.WaitGroup
	mu    sync.Mutex
	room  *sync.Cond
	held  int
	err   error
}

// crewHolds bounds the old bodies that wait to be hashed.
const crewHolds = 64 << 20

func newCrew() *crew {
	c := &crew{slots: make(chan struct{}, max(2, runtime.GOMAXPROCS(0)))}
	c.room = sync.NewCond(&c.mu)
	return c
}

// run starts work that holds size bytes as soon as there is room, and returns the
// first error of any work before it.
func (c *crew) run(size int, work func() error) error {
	size = min(size, crewHolds)
	c.mu.Lock()
	for c.held > 0 && c.held+size > crewHolds {
		c.room.Wait()
	}
	c.held += size
	err := c.err
	c.mu.Unlock()
	if err != nil {
		return err
	}
	c.slots <- struct{}{}
	c.wg.Go(func() {
		err := work()
		c.mu.Lock()
		if c.err == nil {
			c.err = err
		}
		c.held -= size
		c.mu.Unlock()
		c.room.Broadcast()
		<-c.slots
	})
	return nil
}

func (c *crew) wait() error { c.wg.Wait(); return c.err }
