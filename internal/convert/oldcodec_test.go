package convert

import (
	"bytes"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
)

// bigHistoryValue is a compressible payload shaped like a bulk history row.
func bigHistoryValue() []byte {
	return []byte(strings.Repeat(`{"type":"assistant","text":"the builder wrote a long line of history"}`, 400))
}

// TestCodec pins the codec helpers: a compressible value stores as a shorter
// frame under codec 1 and decodes byte-identically, an empty or incompressible
// value stays plain, and an unknown codec is refused.
func TestCodec(t *testing.T) {
	big := bigHistoryValue()
	stored, codec := encodeColumn(big)
	if codec != codecZstd {
		t.Fatalf("compressible codec = %d, want %d", codec, codecZstd)
	}
	if len(stored) >= len(big) {
		t.Errorf("stored %d bytes, want fewer than the plain %d", len(stored), len(big))
	}
	got, err := decodeColumn(stored, codec)
	if err != nil {
		t.Fatalf("decodeColumn: %v", err)
	}
	if !bytes.Equal(got, big) {
		t.Errorf("decoded %d bytes, want the original %d", len(got), len(big))
	}

	for _, value := range [][]byte{nil, {}, []byte("tiny")} {
		plain, pcodec := encodeColumn(value)
		if pcodec != codecPlain {
			t.Errorf("encodeColumn(%q) codec = %d, want %d", value, pcodec, codecPlain)
		}
		if !bytes.Equal(plain, value) {
			t.Errorf("encodeColumn(%q) = %q, want the original value", value, plain)
		}
	}

	noise := make([]byte, 4096)
	if _, err := rand.Read(noise); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	plain, pcodec := encodeColumn(noise)
	if pcodec != codecPlain {
		t.Errorf("incompressible codec = %d, want %d", pcodec, codecPlain)
	}
	if !bytes.Equal(plain, noise) {
		t.Error("the incompressible value came back changed")
	}

	if _, err := decodeColumn([]byte("x"), 9); !errors.Is(err, errOldCodec) {
		t.Errorf("decodeColumn(unknown codec) err = %v, want errOldCodec", err)
	}
}

// TestOversizedValuesStayPlain pins the guard against the shared encoder's
// history: a value above zstdMaxInput is stored plain, so one outsized value --
// a fetched round bundle -- cannot grow the encoder's retained buffers to its
// own size. The value exactly at the limit still compresses, so the boundary is
// the limit itself and not below it.
func TestOversizedValuesStayPlain(t *testing.T) {
	oversized := bytes.Repeat([]byte("bundle contents repeating "), zstdMaxInput/25+1)
	if len(oversized) <= zstdMaxInput {
		t.Fatalf("test value is %d bytes, want more than %d", len(oversized), zstdMaxInput)
	}
	stored, codec := encodeColumn(oversized)
	if codec != codecPlain {
		t.Errorf("oversized codec = %d, want %d", codec, codecZstd)
	}
	if !bytes.Equal(stored, oversized) {
		t.Error("the oversized value came back changed")
	}

	atLimit := bytes.Repeat([]byte("row contents repeating "), zstdMaxInput/23+1)[:zstdMaxInput]
	stored, codec = encodeColumn(atLimit)
	if codec != codecZstd {
		t.Errorf("codec at the limit = %d, want %d", codec, codecZstd)
	}
	if len(stored) >= len(atLimit) {
		t.Errorf("stored %d bytes at the limit, want fewer than the plain %d", len(stored), len(atLimit))
	}
}
