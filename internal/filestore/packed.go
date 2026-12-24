package filestore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
)

// packedContents is contents their owner holds as a zstd frame.
type packedContents struct {
	io.Reader
	frame []byte
}

// Packed is contents that are compressed already. PutAll stores the frame itself
// instead of unpacking it and compressing the contents again, and names it by what
// it unpacks to, like every other file. The frame is not changed, and must not be
// until it is saved.
func Packed(frame []byte) io.Reader {
	return &packedContents{Reader: bytes.NewReader(frame), frame: frame}
}

// writeFrame fills f from a frame, reading it with the limits of every later
// reader, so one they would refuse is an error now. A frame that is no smaller than
// its contents is unpacked, as write would have left them plain.
func (s *Store) writeFrame(f *staged, frame []byte) error {
	dec := newDecoder()
	defer dec.Close()
	unpacked := func() io.Reader {
		_ = dec.Reset(bytes.NewReader(frame)) // only a closed decoder refuses, and then refuses to read too
		return dec.IOReadCloser()
	}
	sum := sha256.New()
	size, err := io.Copy(sum, unpacked())
	if err != nil {
		return err
	}
	if int64(len(frame)) >= size {
		return s.write(f, unpacked())
	}
	Step("write")
	file, err := os.CreateTemp(s.temp(), "put-*")
	if err != nil {
		return err
	}
	if _, err := file.Write(frame); err != nil {
		drop(file)
		return err
	}
	*f = staged{Saved: Saved{Hash: hex.EncodeToString(sum.Sum(nil)), Size: size}, ext: zstdExt, file: file}
	return nil
}
