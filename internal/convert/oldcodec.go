package convert

import (
	"errors"
	"fmt"

	"github.com/klauspost/compress/zstd"
)

// errOldCodec reports a codec value the old version never wrote. Its stored
// bytes cannot be told from plain ones, so they are never handed out as such.
var errOldCodec = errors.New("unknown codec")

// The old version keeps a codec value beside each compressible column: 0 for
// the plain value, 1 for a zstd frame.
const (
	codecPlain = 0
	codecZstd  = 1
)

// One encoder and one decoder are shared by every row. EncodeAll and DecodeAll
// are documented safe for concurrent calls, so they need no lock.
var zstdEncoder, zstdDecoder = newColumnCodec()

// codecConcurrency caps how many encoders and decoders the shared pair keeps.
// Each one holds its own tables and a history buffer that grows to the largest
// value it has handled and never shrinks, and the pool hands them out in turn,
// so every one of them reaches that size. Left at its default of GOMAXPROCS, a
// 22-thread laptop kept about 490 MB for the pool alone.
const codecConcurrency = 2

// newColumnCodec builds the shared pair; its options are constants zstd always
// accepts, so neither constructor can fail. Level 9 has no equivalent in
// klauspost, which exposes named levels, so it maps onto the nearest name.
func newColumnCodec() (*zstd.Encoder, *zstd.Decoder) {
	enc, _ := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(9)),
		zstd.WithEncoderConcurrency(codecConcurrency))
	dec, _ := zstd.NewReader(nil, zstd.WithDecoderConcurrency(codecConcurrency))
	return enc, dec
}

// zstdMaxInput is the largest value encodeColumn compresses. Above it the value
// stays plain: each pooled encoder's history buffer grows to the largest input
// it ever encodes and keeps that size for the process's life.
const zstdMaxInput = 8 << 20

// encodeColumn returns value with the codec to store it under: an empty value,
// an oversized one, or one whose zstd frame is not strictly shorter, stays
// plain, so the guard never grows a row.
func encodeColumn(value []byte) ([]byte, int) {
	if len(value) == 0 || len(value) > zstdMaxInput {
		return value, codecPlain
	}
	frame := zstdEncoder.EncodeAll(value, nil)
	if len(frame) >= len(value) {
		return value, codecPlain
	}
	return frame, codecZstd
}

func decodeColumn(value []byte, codec int) ([]byte, error) {
	switch codec {
	case codecPlain:
		return value, nil
	case codecZstd:
		out, err := zstdDecoder.DecodeAll(value, nil)
		if err != nil {
			return nil, fmt.Errorf("decode column: zstd: %w", err)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("decode column: codec %d: %w", codec, errOldCodec)
	}
}
