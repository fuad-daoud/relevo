package hlc

import (
	"errors"
	"math"
	"testing"
	"time"
)

// memory is a position in memory.
type memory struct {
	text   string
	saved  bool
	getErr error
	putErr error
}

func (m *memory) Get() (string, bool, error) { return m.text, m.saved, m.getErr }

func (m *memory) Put(text string) error {
	if m.putErr != nil {
		return m.putErr
	}
	m.text, m.saved = text, true
	return nil
}

var wall = time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)

func mustNext(t *testing.T, p Position, now time.Time) Stamp {
	t.Helper()
	s, err := Next(p, now)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	return s
}

// TestNextNeverRunsBackwards steps the wall clock back between two stamps, as a
// corrected clock or a restored machine does, and then holds it still: every
// stamp is above the one before. Each call reads the saved position again, as a
// new process would.
func TestNextNeverRunsBackwards(t *testing.T) {
	p := &memory{}
	last := mustNext(t, p, wall)
	if last != At(wall) {
		t.Errorf("first stamp = %d, want the wall clock's %d", last, At(wall))
	}
	for i := range 8 {
		next := mustNext(t, p, wall.Add(-time.Minute))
		if next != last+1 {
			t.Fatalf("stamp %d after the clock stepped back = %d, want %d", i, next, last+1)
		}
		last = next
	}
	if next := mustNext(t, p, wall.Add(time.Millisecond)); next != At(wall.Add(time.Millisecond)) {
		t.Errorf("stamp once the clock moved on = %d, want the new millisecond's first", next)
	}
}

// TestNextCountsIntoTheNextMillisecond pins the 65537th stamp of one
// millisecond: it is still above the one before it.
func TestNextCountsIntoTheNextMillisecond(t *testing.T) {
	full := At(wall) + 1<<counterBits - 1
	p := &memory{text: full.String(), saved: true}
	if got := mustNext(t, p, wall); got != full+1 || got != At(wall.Add(time.Millisecond)) {
		t.Errorf("stamp after a full millisecond = %d, want %d", got, full+1)
	}
	if got := mustNext(t, p, wall.Add(time.Millisecond)); got != full+2 {
		t.Errorf("stamp in the millisecond already counted into = %d, want %d", got, full+2)
	}
}

// TestNextBeforeTheEpoch pins that a wall clock before 1970 issues a low stamp
// that is not zero, and not one from the far future.
func TestNextBeforeTheEpoch(t *testing.T) {
	if got := mustNext(t, &memory{}, time.Unix(-1, 0)); got != 1 {
		t.Errorf("stamp before 1970 = %d, want 1", got)
	}
}

// TestNextRefusesAtTheTop pins that the last stamp of all does not wrap round to
// a low one.
func TestNextRefusesAtTheTop(t *testing.T) {
	top := Stamp(math.MaxUint64)
	p := &memory{text: top.String(), saved: true}
	if got, err := Next(p, wall); !errors.Is(err, ErrExhausted) || got != 0 {
		t.Errorf("Next at the top = %d, %v, want ErrExhausted", got, err)
	}
	if p.text != top.String() {
		t.Errorf("saved position = %s, want it unchanged", p.text)
	}
}

// TestObserveMovesPast pins that a stamp seen from a machine whose clock runs
// ahead pushes this machine's own stamps above it.
func TestObserveMovesPast(t *testing.T) {
	p := &memory{}
	seen := At(wall.Add(time.Hour))
	if err := Observe(p, seen); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if next := mustNext(t, p, wall); next != seen+1 {
		t.Errorf("Next after observing %d = %d, want %d", seen, next, seen+1)
	}
}

// TestObserveBelowTheSavedPositionChangesNothing pins that an entry that arrives
// again does not move the clock.
func TestObserveBelowTheSavedPositionChangesNothing(t *testing.T) {
	p := &memory{}
	issued := mustNext(t, p, wall)
	p.putErr = errors.New("nothing to save")
	for _, seen := range []Stamp{1, issued} {
		if err := Observe(p, seen); err != nil {
			t.Fatalf("Observe(%d): %v", seen, err)
		}
	}
	if p.text != issued.String() {
		t.Errorf("saved position = %s, want %s", p.text, issued)
	}
}

// TestAnUnreadablePositionIsAnError pins that a position that cannot be read is
// never taken for none: that would issue every used stamp again.
func TestAnUnreadablePositionIsAnError(t *testing.T) {
	failed := errors.New("the disk is gone")
	for name, tc := range map[string]struct {
		position memory
		want     error
	}{
		"not a number":   {memory{text: "soon", saved: true}, ErrInvalid},
		"empty":          {memory{saved: true}, ErrInvalid},
		"negative":       {memory{text: "-1", saved: true}, ErrInvalid},
		"a leading zero": {memory{text: "01", saved: true}, ErrInvalid},
		"a failed read":  {memory{getErr: failed}, failed},
	} {
		t.Run(name, func(t *testing.T) {
			p := tc.position
			if _, err := Next(&p, wall); !errors.Is(err, tc.want) {
				t.Errorf("Next = %v, want %v", err, tc.want)
			}
			if err := Observe(&p, At(wall)); !errors.Is(err, tc.want) {
				t.Errorf("Observe = %v, want %v", err, tc.want)
			}
			if p != tc.position {
				t.Errorf("saved position = %+v, want it unchanged", p)
			}
		})
	}
}

// TestAnUnsavedStampIsAnError pins that a stamp whose position could not be
// saved is refused: the next caller would be given it again.
func TestAnUnsavedStampIsAnError(t *testing.T) {
	failed := errors.New("read-only")
	p := &memory{putErr: failed}
	if _, err := Next(p, wall); !errors.Is(err, failed) {
		t.Errorf("Next = %v, want %v", err, failed)
	}
	if err := Observe(p, At(wall)); !errors.Is(err, failed) {
		t.Errorf("Observe = %v, want %v", err, failed)
	}
}

func TestParseStampTakesOneForm(t *testing.T) {
	for _, s := range []Stamp{0, 7, At(wall), math.MaxUint64} {
		if got, err := ParseStamp(s.String()); err != nil || got != s {
			t.Errorf("ParseStamp(%q) = %d, %v, want %d", s.String(), got, err, s)
		}
	}
	for _, text := range []string{"", "x", "-1", "+1", "01", " 1", "1 ", "0x1", "1_000", "18446744073709551616"} {
		if got, err := ParseStamp(text); !errors.Is(err, ErrInvalid) || got != 0 {
			t.Errorf("ParseStamp(%q) = %d, %v, want ErrInvalid", text, got, err)
		}
	}
}

// TestAStampTellsItsTime pins that the counter in a stamp is no part of its time.
func TestAStampTellsItsTime(t *testing.T) {
	now := wall.Add(7*time.Millisecond + 400*time.Microsecond)
	p := &memory{}
	for range 3 {
		if got := mustNext(t, p, now).Time(); !got.Equal(now.Truncate(time.Millisecond)) {
			t.Errorf("Time = %v, want %v", got, now.Truncate(time.Millisecond))
		}
	}
}
