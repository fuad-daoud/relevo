// Package hlc issues the stamps that order edits made on several machines. A
// wall clock alone orders nothing across machines, so a stamp is the wall clock
// held above every stamp this machine has issued or seen. The caller keeps the
// position, in the transaction of the edit it stamps.
package hlc

import (
	"errors"
	"fmt"
	"strconv"
	"time"
)

// ErrInvalid reports text that is not a stamp.
var ErrInvalid = errors.New("not a valid stamp")

// ErrExhausted reports a saved position with no stamp above it.
var ErrExhausted = errors.New("no stamp is left above the saved one")

// counterBits is the width of a stamp's low-bit counter: 65536 stamps fit in one
// millisecond, and the wall clock keeps 48 bits, enough past the year 10000.
const counterBits = 16

// Stamp is one position in a machine's 64-bit hybrid clock: the milliseconds it
// was issued at shifted up, plus a counter that separates two stamps issued in
// one millisecond. No issued stamp is zero, so zero can mean "never edited".
type Stamp uint64

// String is the decimal text a stamp is stored and sent as.
func (s Stamp) String() string { return strconv.FormatUint(uint64(s), 10) }

// Time is the wall clock a stamp was issued at, to the millisecond. It is ahead of the
// real one where the stamp counted on from a position that was.
func (s Stamp) Time() time.Time { return time.UnixMilli(int64(s >> counterBits)) }

// ParseStamp reads the decimal text of a stamp. The bytes can come from another
// machine, so only the one canonical form is taken: a sign, a leading zero or
// whitespace would let one stamp be written two ways.
func ParseStamp(text string) (Stamp, error) {
	value, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("hlc: stamp %q is not a decimal number: %w: %w", text, err, ErrInvalid)
	}
	if text != strconv.FormatUint(value, 10) {
		return 0, fmt.Errorf("hlc: stamp %q is not in canonical decimal form: %w", text, ErrInvalid)
	}
	return Stamp(value), nil
}

// Position is where the highest stamp this machine has issued or seen is kept.
// Both methods run in one write transaction of the caller's, the one that saves
// what the stamp is for: two processes then never read the same position, and a
// rolled-back edit gives its stamp back. Get answers false when none was saved.
type Position interface {
	Get() (string, bool, error)
	Put(text string) error
}

// Next issues the stamp after every one this machine has issued or seen, and
// saves it. It follows the wall clock while that is ahead. With a wall clock at
// or behind the saved position it counts on from there: a clock that was set
// back would otherwise let a later edit lose to an earlier one.
func Next(p Position, now time.Time) (Stamp, error) {
	saved, err := read(p)
	if err != nil {
		return 0, err
	}
	next := max(At(now), saved+1)
	if next <= saved {
		return 0, fmt.Errorf("hlc: after %s: %w", saved, ErrExhausted)
	}
	return next, write(p, next)
}

// Observe raises the saved position to seen, so that no stamp at or below one
// seen from another machine is issued here. A stamp the position already covers
// changes nothing: the same entry can arrive many times.
func Observe(p Position, seen Stamp) error {
	saved, err := read(p)
	if err != nil || seen <= saved {
		return err
	}
	return write(p, seen)
}

// At is the first stamp of now's millisecond, for a change that is stamped later than it was
// made. No clock issued it, so whoever stores it observes it too. A wall clock before 1970
// counts as 1970: its negative milliseconds would read as the far future.
func At(now time.Time) Stamp {
	return Stamp(uint64(max(now.UnixMilli(), 0)) << counterBits)
}

// read is the saved position, or zero when none was saved. A position it cannot
// read is an error and not zero, which would issue every used stamp again.
func read(p Position) (Stamp, error) {
	text, ok, err := p.Get()
	if err != nil {
		return 0, fmt.Errorf("hlc: read the saved position: %w", err)
	}
	if !ok {
		return 0, nil
	}
	return ParseStamp(text)
}

func write(p Position, s Stamp) error {
	if err := p.Put(s.String()); err != nil {
		return fmt.Errorf("hlc: save %s: %w", s, err)
	}
	return nil
}
