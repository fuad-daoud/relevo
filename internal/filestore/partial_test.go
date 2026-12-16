package filestore

import (
	"errors"
	"os"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func partial(t *testing.T, s *Store, hash string) *Partial {
	t.Helper()
	p, err := s.Partial(hash)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func write(t *testing.T, p *Partial, b []byte) {
	t.Helper()
	before := p.Offset()
	if n, err := p.Write(b); err != nil || n != len(b) {
		t.Fatalf("Write = %d, %v; want %d", n, err, len(b))
	}
	if p.Offset() != before+int64(len(b)) {
		t.Fatalf("Offset = %d after %d bytes at %d", p.Offset(), len(b), before)
	}
}

func TestPartialResumesAndRefusesWrongContents(t *testing.T) {
	s := newStore(t)
	want := text(100_000, "x")
	hash := hashOf(want)

	p := partial(t, s, hash)
	write(t, p, want[:10_000])
	write(t, p, want[10_000:40_000])
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if has, err := s.Has(hash); has || err != nil {
		t.Errorf("Has = %v, %v for an unfinished arrival", has, err)
	}

	// Another process, a day later.
	s, err := Open(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	p = partial(t, s, hash)
	if p.Offset() != 40_000 {
		t.Fatalf("resumed at %d, want 40000", p.Offset())
	}
	write(t, p, []byte("not what was asked for"))
	if err := p.Finish(); !errors.Is(err, ErrWrongContents) {
		t.Fatalf("Finish = %v, want ErrWrongContents", err)
	}
	if _, err := s.Open(hash); !errors.Is(err, ErrMissing) {
		t.Errorf("Open = %v, want ErrMissing", err)
	}
	if got := walked(t, s); len(got) != 0 {
		t.Errorf("%d files stored, want none", len(got))
	}
	wantNoTemps(t, s)

	p = partial(t, s, hash)
	if p.Offset() != 0 {
		t.Fatalf("started again at %d, want 0", p.Offset())
	}
	write(t, p, want)
	if err := p.Finish(); err != nil {
		t.Fatal(err)
	}
	wantStored(t, s, want)
	wantNoTemps(t, s)
}

func TestFinishReplacesADamagedFile(t *testing.T) {
	s := newStore(t)
	want := noise(10_000, 1)
	hash := put(t, s, want)
	writeFile(t, s.path(hash, plainExt), make([]byte, len(want)))
	p := partial(t, s, hash)
	write(t, p, want)
	if err := p.Finish(); err != nil {
		t.Fatal(err)
	}
	wantStored(t, s, want)
}

func TestTwoArrivalsOfOneFileDoNotMix(t *testing.T) {
	s := newStore(t)
	want := noise(90_000, 1)
	hash := hashOf(want)
	a := partial(t, s, hash)
	b := partial(t, s, hash)
	write(t, a, want[:30_000])
	write(t, b, want[:20_000])
	write(t, a, want[30_000:60_000])
	write(t, b, want[20_000:])
	write(t, a, want[60_000:])
	write(t, b, []byte("more than the file")) // and only b is wrong
	if err := a.Finish(); err != nil {
		t.Errorf("first: %v", err)
	}
	if err := b.Finish(); !errors.Is(err, ErrWrongContents) {
		t.Errorf("second: %v, want ErrWrongContents", err)
	}
	wantStored(t, s, want)
	wantNoTemps(t, s)
}

// TestArrivalIsNeverUnpacked sends a small frame that unpacks to 64 MB.
func TestArrivalIsNeverUnpacked(t *testing.T) {
	s := newStore(t)
	huge := make([]byte, 64<<20)
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	bomb := enc.EncodeAll(huge, nil)

	p := partial(t, s, hashOf(huge))
	write(t, p, bomb)
	if err := p.Finish(); !errors.Is(err, ErrWrongContents) {
		t.Errorf("Finish = %v for a frame sent as its contents, want ErrWrongContents", err)
	}

	p = partial(t, s, hashOf(bomb))
	write(t, p, bomb)
	if err := p.Finish(); err != nil {
		t.Fatal(err)
	}
	wantStored(t, s, bomb)
	if stored := walked(t, s)[hashOf(bomb)]; stored > int64(len(bomb)) {
		t.Errorf("%d bytes stored for the %d that arrived", stored, len(bomb))
	}
}

func TestAFinishThatCannotSaveCanBeTriedAgain(t *testing.T) {
	for _, at := range []string{"write", "rename"} {
		t.Run(at, func(t *testing.T) {
			s := newStore(t)
			want := noise(1000, 1)
			hash := hashOf(want)
			p := partial(t, s, hash)
			write(t, p, want)

			// A file takes the place of a folder that Finish needs.
			folder := s.temp()
			if at == "rename" {
				folder = s.shard(hash)
			}
			aside := s.dir + "-aside"
			if at == "write" {
				if err := os.Rename(folder, aside); err != nil {
					t.Fatal(err)
				}
			}
			writeFile(t, folder, nil)
			if err := p.Finish(); err == nil || errors.Is(err, ErrWrongContents) {
				t.Fatalf("Finish = %v, want the failed save", err)
			}
			if err := os.Remove(folder); err != nil {
				t.Fatal(err)
			}
			if at == "write" {
				if err := os.Rename(aside, folder); err != nil {
					t.Fatal(err)
				}
			}

			p = partial(t, s, hash)
			if p.Offset() != int64(len(want)) {
				t.Fatalf("resumed at %d, want %d", p.Offset(), len(want))
			}
			if err := p.Finish(); err != nil {
				t.Fatal(err)
			}
			wantStored(t, s, want)
			wantNoTemps(t, s)
		})
	}
}

func TestAClosedPartialTakesNothing(t *testing.T) {
	s := newStore(t)
	p := partial(t, s, hashOf([]byte("x")))
	if err := errors.Join(p.Close(), p.Close()); err != nil {
		t.Errorf("Close: %v", err)
	}
	if n, err := p.Write([]byte("x")); err == nil || n != 0 || p.Offset() != 0 {
		t.Errorf("Write = %d, %v at %d; want an error", n, err, p.Offset())
	}
	if err := p.Finish(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("Finish = %v, want ErrClosed", err)
	}
	if has, err := s.Has(hashOf([]byte("x"))); has || err != nil {
		t.Errorf("Has = %v, %v; want false", has, err)
	}
}
