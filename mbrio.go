package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/open-source-firmware/go-tcg-storage/pkg/core"
	"github.com/open-source-firmware/go-tcg-storage/pkg/core/table"
)

// mbrFile exposes the TCG Storage shadow MBR byte table as something that
// satisfies go-diskfs's backend File/WritableFile interfaces.
//
// The shadow MBR is a byte-addressable table on the drive. MBR_Read/MBR_Write
// only support a single Get/Set per call, bounded in length by the drive's
// token size; this adapter does the chunking so callers see a flat
// ReadAt/WriteAt surface with the table's Size as the apparent file size.
type mbrFile struct {
	s     *core.Session
	info  *table.MBRTableInfo
	chunk uint  // max bytes per single MBR_Read/MBR_Write call
	pos   int64 // Read()/Seek() cursor
	name  string
}

func newMBRFile(s *core.Session, name string) (*mbrFile, error) {
	mi, err := table.MBR_TableInfo(s)
	if err != nil {
		return nil, fmt.Errorf("MBR_TableInfo: %w", err)
	}
	chunk := mi.SuggestBufferSize(s)
	if chunk == 0 {
		return nil, errors.New("SuggestBufferSize returned 0")
	}
	return &mbrFile{s: s, info: mi, chunk: chunk, name: name}, nil
}

// --- fs.File ---

func (m *mbrFile) Stat() (fs.FileInfo, error) { return mbrFileInfo{m: m}, nil }

func (m *mbrFile) Read(p []byte) (int, error) {
	n, err := m.ReadAt(p, m.pos)
	m.pos += int64(n)
	return n, err
}

func (m *mbrFile) Close() error { return nil }

// --- io.Seeker ---

func (m *mbrFile) Seek(offset int64, whence int) (int64, error) {
	var np int64
	switch whence {
	case io.SeekStart:
		np = offset
	case io.SeekCurrent:
		np = m.pos + offset
	case io.SeekEnd:
		np = int64(m.info.Size) + offset
	default:
		return 0, fmt.Errorf("invalid whence %d", whence)
	}
	if np < 0 {
		return 0, fmt.Errorf("negative seek position %d", np)
	}
	m.pos = np
	return np, nil
}

// --- io.ReaderAt ---

func (m *mbrFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative offset %d", off)
	}
	size := int64(m.info.Size)
	if off >= size {
		return 0, io.EOF
	}
	// Truncate request at end of table.
	if off+int64(len(p)) > size {
		p = p[:size-off]
	}
	total := 0
	cur := off
	for len(p) > 0 {
		n := int(m.chunk)
		if n > len(p) {
			n = len(p)
		}
		read, err := table.MBR_Read(m.s, p[:n], uint32(cur))
		total += read
		cur += int64(read)
		p = p[read:]
		if err != nil {
			return total, err
		}
		if read == 0 {
			return total, io.ErrUnexpectedEOF
		}
	}
	if off+int64(total) >= size {
		return total, io.EOF
	}
	return total, nil
}

// --- io.WriterAt ---
//
// WriteAt does not transparently read-modify-write unaligned edges — if the
// drive reports a MandatoryWriteGranularity > 1 the caller (go-diskfs) must
// issue aligned writes. go-diskfs works in logical sector units (default 512),
// and typical drives report a granularity of 1 or a sector size, so alignment
// falls out naturally.
func (m *mbrFile) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative offset %d", off)
	}
	size := int64(m.info.Size)
	if off+int64(len(p)) > size {
		return 0, fmt.Errorf("write past end of MBR table: off=%d len=%d size=%d", off, len(p), size)
	}
	gran := uint32(m.info.MandatoryWriteGranularity)
	if gran > 1 {
		if uint32(off)%gran != 0 || uint32(len(p))%gran != 0 {
			return 0, fmt.Errorf("unaligned write (off=%d len=%d, granularity=%d)", off, len(p), gran)
		}
	}
	total := 0
	cur := off
	for len(p) > 0 {
		n := int(m.chunk)
		if n > len(p) {
			n = len(p)
		}
		// Keep each chunk aligned too, so we never straddle a boundary badly.
		if gran > 1 {
			n -= n % int(gran)
			if n == 0 {
				n = len(p)
			}
		}
		w, err := table.MBR_Write(m.s, p[:n], uint32(cur))
		total += w
		cur += int64(w)
		p = p[w:]
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// --- fs.FileInfo ---

type mbrFileInfo struct{ m *mbrFile }

func (fi mbrFileInfo) Name() string       { return fi.m.name }
func (fi mbrFileInfo) Size() int64        { return int64(fi.m.info.Size) }
func (fi mbrFileInfo) Mode() os.FileMode  { return 0o600 } // regular file
func (fi mbrFileInfo) ModTime() time.Time { return time.Time{} }
func (fi mbrFileInfo) IsDir() bool        { return false }
func (fi mbrFileInfo) Sys() any           { return nil }
