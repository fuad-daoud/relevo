package filestore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"

	"github.com/klauspost/compress/zstd"
)

// maxWindow is the most memory a compressed file may ask for to be read. It is
// the zstd tool's own limit, so every file relevo can read the tool can too.
const maxWindow = 128 << 20

var errContents = errors.New("the contents do not match the name")

// contents is one stored file, decompressed as it is read.
type contents struct {
	io.Reader
	file *os.File
	dec  *zstd.Decoder
	// size is that of the contents, known once they were checked.
	size int64
}

func (c *contents) Close() error {
	if c.dec != nil {
		c.dec.Close()
	}
	return c.file.Close()
}

func newDecoder() *zstd.Decoder {
	// The options are constants zstd accepts, so this cannot fail.
	dec, _ := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxWindow(maxWindow))
	return dec
}

// checked reads f to its end and returns it at its start again when it holds
// what hash names. Both readings use the one open file: a save that replaces the
// path in between cannot swap what was checked for something else. The contents
// only ever stream through, so a small file that unpacks to a huge one costs time
// and never memory. On an error f stays the caller's to close.
func checked(f *os.File, ext, hash string) (*contents, error) {
	c := &contents{Reader: f, file: f}
	if ext == zstdExt {
		c.dec = newDecoder()
		c.Reader = c.dec
	}
	err := c.check(hash)
	if err != nil && c.dec != nil {
		c.dec.Close()
	}
	return c, err
}

func (c *contents) check(hash string) error {
	if err := c.rewind(); err != nil {
		return err
	}
	sum := sha256.New()
	size, err := io.Copy(sum, c.Reader)
	if err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != hash {
		return errContents
	}
	c.size = size
	return c.rewind()
}

func (c *contents) rewind() error {
	_, err := c.file.Seek(0, io.SeekStart)
	if err == nil && c.dec != nil {
		err = c.dec.Reset(c.file)
	}
	return err
}
