package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// benchBinding is a live binding that a benchmark goes on saving.
type benchBinding struct {
	s *Store
	b Binding
}

func (l *benchBinding) save(tb testing.TB, entries ...LogEntry) {
	tb.Helper()
	if err := l.s.WithLock(func(tx *Tx) error { return tx.SaveWithLog(l.b, entries...) }); err != nil {
		tb.Fatal(err)
	}
}

// round sends one round and closes it, as two saves.
func (l *benchBinding) round(tb testing.TB) {
	tb.Helper()
	l.save(tb, LogEntry{Round: l.b.Round, Direction: DirToBuilder, Kind: KindPrompt,
		Payload: strings.Repeat("what to do, and how to see that it is done\n", 40)})

	report := strings.Repeat("what was done, and how it was seen to work\n", 60)
	path := l.s.ReportPath(l.b.Name, l.b.Round)
	if err := os.MkdirAll(filepath.Dir(path), bindingDirMode); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(report), bindingFileMode); err != nil {
		tb.Fatal(err)
	}
	closed := LogEntry{Round: l.b.Round, Direction: DirToMasterMind, Kind: KindReport, Payload: report}
	l.b.Round++
	l.save(tb, closed)
}

// BenchmarkSaveOfALongBinding is the cost of a save of a binding with 200 rounds. Every
// send, close and halt waits for one, so it must not grow with what the binding did
// before.
func BenchmarkSaveOfALongBinding(b *testing.B) {
	long := func(b *testing.B) *benchBinding {
		b.Helper()
		l := &benchBinding{s: newStore(b), b: newBinding("long", "/repo")}
		for range 200 {
			l.round(b)
		}
		return l
	}
	b.Run("a round", func(b *testing.B) {
		l := long(b)
		for b.Loop() {
			l.round(b)
		}
	})
	b.Run("a state", func(b *testing.B) {
		l := long(b)
		states := []State{StatePaused, StateActive}
		for i := 0; b.Loop(); i++ {
			l.b.State = states[i%2]
			l.save(b)
		}
	})
}
