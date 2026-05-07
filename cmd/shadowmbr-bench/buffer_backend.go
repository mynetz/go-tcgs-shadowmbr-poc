package main

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/diskfs/go-diskfs/backend"
)

// bufferBackend is a fixed-size in-memory backend.Storage suitable for
// passing to diskfs.OpenBackend in place of a real file. It supports
// ReadAt/WriteAt/Seek and reports a stable Stat() size, which is everything
// go-diskfs needs for GPT + FAT32 creation.
//
// Bounds: WriteAt past end-of-buffer returns an error; reads past end
// return io.EOF. The buffer never grows.
type bufferBackend struct {
	buf  []byte
	pos  int64
	name string
}

func newBufferBackend(size int64) *bufferBackend {
	return &bufferBackend{
		buf:  make([]byte, size),
		name: "ram-image",
	}
}

func (b *bufferBackend) Bytes() []byte { return b.buf }

// fs.File / io.Reader / io.Closer / io.Seeker / io.ReaderAt / io.WriterAt
// implementation matching what go-diskfs needs.

func (b *bufferBackend) Stat() (fs.FileInfo, error) { return bufferFileInfo{size: int64(len(b.buf)), name: b.name}, nil }
func (b *bufferBackend) Close() error               { return nil }

func (b *bufferBackend) Read(p []byte) (int, error) {
	n, err := b.ReadAt(p, b.pos)
	b.pos += int64(n)
	return n, err
}

func (b *bufferBackend) Seek(offset int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = b.pos + offset
	case io.SeekEnd:
		abs = int64(len(b.buf)) + offset
	default:
		return 0, fmt.Errorf("bufferBackend: invalid whence %d", whence)
	}
	if abs < 0 {
		return 0, fmt.Errorf("bufferBackend: negative seek %d", abs)
	}
	b.pos = abs
	return abs, nil
}

func (b *bufferBackend) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("bufferBackend: negative ReadAt offset %d", off)
	}
	if off >= int64(len(b.buf)) {
		return 0, io.EOF
	}
	n := copy(p, b.buf[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (b *bufferBackend) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("bufferBackend: negative WriteAt offset %d", off)
	}
	if off+int64(len(p)) > int64(len(b.buf)) {
		return 0, fmt.Errorf("bufferBackend: WriteAt off=%d len=%d exceeds buffer size %d",
			off, len(p), len(b.buf))
	}
	return copy(b.buf[off:], p), nil
}

// backend.Storage interface bits:

func (b *bufferBackend) Sys() (*os.File, error) { return nil, backend.ErrNotSuitable }
func (b *bufferBackend) Writable() (backend.WritableFile, error) {
	return b, nil
}
func (b *bufferBackend) Path() string { return "" }

// bufferFileInfo is a minimal fs.FileInfo for bufferBackend's Stat().
type bufferFileInfo struct {
	size int64
	name string
}

func (i bufferFileInfo) Name() string       { return i.name }
func (i bufferFileInfo) Size() int64        { return i.size }
func (i bufferFileInfo) Mode() os.FileMode  { return 0o600 }
func (i bufferFileInfo) ModTime() time.Time { return time.Time{} }
func (i bufferFileInfo) IsDir() bool        { return false }
func (i bufferFileInfo) Sys() any           { return nil }

// ensure bufferBackend implements backend.Storage at compile time.
var _ backend.Storage = (*bufferBackend)(nil)
