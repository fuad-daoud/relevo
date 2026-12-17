package filestore

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func frameOf(t *testing.T, b []byte, level zstd.EncoderLevel) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(level))
	if err != nil {
		t.Fatal(err)
	}
	return enc.EncodeAll(b, nil)
}

func putPacked(s *Store, frame []byte) ([]Saved, error) {
	given := false
	return s.PutAll(func() (io.Reader, bool, error) {
		if given {
			return nil, false, nil
		}
		given = true
		return Packed(frame), true, nil
	})
}

// TestAFrameIsStoredAsItIs pins both halves: the bytes on the disk are the frame's
// own, and the file is named by and reads as what the frame holds.
func TestAFrameIsStoredAsItIs(t *testing.T) {
	s := newStore(t)
	want := text(200_000, "a line of history")
	frame := frameOf(t, want, zstd.SpeedBestCompression)
	saved, err := putPacked(s, frame)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 || saved[0] != (Saved{Hash: hashOf(want), Size: int64(len(want))}) {
		t.Fatalf("saved %v, want the contents' own hash and size", saved)
	}
	stored, err := os.ReadFile(storedPath(t, s, hashOf(want)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, frame) {
		t.Error("the frame was made again")
	}
	wantStored(t, s, want)
	wantNoTemps(t, s)
}

func TestAFrameLargerThanItsContentsIsUnpacked(t *testing.T) {
	s := newStore(t)
	for _, want := range [][]byte{nil, []byte("ok\n"), noise(5000, 3)} {
		frame := append(frameOf(t, want, zstd.SpeedDefault), frameOf(t, nil, zstd.SpeedDefault)...)
		if _, err := putPacked(s, frame); err != nil {
			t.Fatal(err)
		}
		if got := storedPath(t, s, hashOf(want)); got != s.path(hashOf(want), plainExt) {
			t.Errorf("%d bytes stored as %s", len(want), got)
		}
		wantStored(t, s, want)
	}
}

func TestAFrameThatCannotBeReadIsNotSaved(t *testing.T) {
	whole := frameOf(t, text(200_000, "x"), zstd.SpeedDefault)
	for name, frame := range map[string][]byte{"no frame": []byte("plain text"), "cut short": whole[:len(whole)/2]} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			if _, err := putPacked(s, frame); err == nil {
				t.Error("saved")
			}
			if got := walked(t, s); len(got) != 0 {
				t.Errorf("%d files stored, want none", len(got))
			}
			wantNoTemps(t, s)
		})
	}
}

func TestAFrameThatCannotBeWrittenIsAnError(t *testing.T) {
	s := newStore(t)
	if err := os.RemoveAll(s.temp()); err != nil {
		t.Fatal(err)
	}
	if _, err := putPacked(s, frameOf(t, text(200_000, "x"), zstd.SpeedDefault)); err == nil {
		t.Error("saved without a place to write")
	}
}
