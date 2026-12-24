package relevo

import (
	"fmt"
	"io"
	"math"

	"github.com/fuad-daoud/relevo/internal/db"
)

// roomCheckedEvery is how much of a file arrives between two looks at the free space.
const roomCheckedEvery = 1 << 20

// arrival is a round's files that are not saved here. Sizes are floats, as a server names
// them and no sum of them may wrap around.
type arrival struct {
	files []db.RoundFile
	// left is what is still to come of each file.
	left []float64
	// largest is the size of the largest file. All of them have arrived before the first
	// is stored, and each is stored beside its arrival, which goes only then.
	largest float64
}

// arriving reads what is still to come of the files.
func (c roundCollector) arriving(files []db.RoundFile) (arrival, error) {
	var a arrival
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		if seen[f.Hash] {
			continue
		}
		seen[f.Hash] = true
		have, err := c.rt.Store.HasSaved(f.Hash)
		if err != nil {
			return a, fmt.Errorf("%s: %w", f.Name, err)
		}
		if have {
			continue
		}
		p, err := c.rt.Store.Arriving(f.Hash, f.Bytes)
		if err != nil {
			return a, fmt.Errorf("%s: %w", f.Name, err)
		}
		_ = p.Close() // only its offset was wanted
		a.files = append(a.files, f)
		a.left = append(a.left, float64(f.Bytes)-float64(p.Offset()))
		a.largest = max(a.largest, float64(f.Bytes))
	}
	return a, nil
}

// after is what is still to come of the files behind the one at i.
func (a arrival) after(i int) (left float64) {
	for _, n := range a.left[i+1:] {
		left += n
	}
	return left
}

// room refuses to go on when the disk would not keep the policy's minimum free with size
// more on it. The sentence that says so is stored on that same disk, so it has to come
// while there is room for it. Free space that cannot be read stops nothing.
func (c roundCollector) room(size float64) error {
	dir := c.rt.Store.StoresDir()
	avail, err := diskFree(c.rt)(dir)
	if err != nil {
		warnOnce(c.server, "collect-room", "free space unreadable, collecting without a look at it", "path", dir, "err", err)
		return nil
	}
	free, keep := float64(avail), float64(c.rt.Policy.DiskMinFreeBytes())
	if free >= size+keep {
		return nil
	}
	return fmt.Errorf("the disk of %s is %s GB short: %s GB are free, and the round needs %s GB, of which %s GB stay free (policy.disk_min_free_gb)",
		dir, gibUp(size+keep-free), gib(avail), gibUp(size+keep), gibUp(keep))
}

// gibUp is gib rounded up, as a shortage must never read as none.
func gibUp(n float64) string {
	return fmt.Sprintf("%.1f", math.Ceil(n/(1<<30)*10)/10)
}

// roomyWriter asks for room while a file arrives, since others write to the disk too.
type roomyWriter struct {
	dst     io.Writer
	room    func() error
	written int
}

func (w *roomyWriter) Write(b []byte) (int, error) {
	if w.written += len(b); w.written >= roomCheckedEvery {
		w.written = 0
		if err := w.room(); err != nil {
			return 0, err
		}
	}
	return w.dst.Write(b)
}
