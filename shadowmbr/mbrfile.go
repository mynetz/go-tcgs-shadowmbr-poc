// Package shadowmbr exposes the TCG Storage shadow MBR byte table as a
// filesystem-friendly byte-addressable storage so that go-diskfs can
// format and write to it as if it were a regular disk image.
//
// The package wraps go-tcg-storage's MBR_TableInfo / MBR_Read / MBR_Write
// primitives in an io.ReaderAt + io.WriterAt + io.Seeker that satisfies
// go-diskfs's backend.Storage interface.
package shadowmbr

import (
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"time"

	"github.com/open-source-firmware/go-tcg-storage/pkg/core"
	"github.com/open-source-firmware/go-tcg-storage/pkg/core/table"
)

// fallbackInfo is used when MBR_TableInfo fails or returns a zero Size.
// 256 MiB is the minimum shadow MBR size mandated by the Opal SSC, and
// granularity 1 is conservative — every drive seen in the wild reports
// 1, 4, or 512, all of which are satisfied by 512-byte sector writes.
//
// Drives that don't populate column 7 of their Locking_MBRTable row in the
// Base TableTable trigger this path. Legacy bulk-upload code (e.g.
// sedutil-cli's loadPBA) never queried the size at all and worked on those
// drives; this fallback restores the same forgiving behaviour for the new
// MBRFile-based provisioning path.
var fallbackInfo = table.MBRTableInfo{
	Size:                         256 * 1024 * 1024,
	MandatoryWriteGranularity:    1,
	RecommendedAccessGranularity: 1,
}

// IOTraceFunc is an optional hook for observing every backend MBR_Read /
// MBR_Write call issued by an MBRFile. op is "read" or "write", off and
// length are the byte offset and length of the call as issued to the drive,
// dur is wall-clock time spent in the underlying TCG method, and err is the
// error (if any) returned by that call.
//
// Production code does not set this; it exists for debug tooling and tests
// that need visibility into the per-call timing pattern.
type IOTraceFunc func(op string, off int64, length int, dur time.Duration, err error)

// MBRFile is an adapter that presents a go-tcg-storage LockingSP session's
// shadow MBR byte table as an fs.File + io.ReaderAt + io.WriterAt + io.Seeker.
//
// It satisfies the minimum surface go-diskfs needs: the backend/file adapter
// inspects the underlying storage for these interfaces, and go-diskfs'
// initDisk uses Stat() to get the device size.
//
// Stat() reports a regular-file mode (0o600, no ModeDevice bit) so that
// disk.DetermineDeviceType returns DeviceTypeFile and the library never
// attempts an ioctl against the synthetic backend via Sys().
type MBRFile struct {
	sess *core.Session
	info *table.MBRTableInfo
	pos  int64

	// readChunk and writeChunk are the maximum payload lengths for a single
	// MBR_Read or MBR_Write call respectively. They are bounded
	// independently because the directional limits differ:
	//
	//   - writes are host→TPer, bounded by TPerProperties (the TPer's
	//     receive capacity);
	//   - reads are TPer→host, bounded by HostProperties (the host's
	//     receive capacity advertised back to the TPer during properties
	//     negotiation).
	//
	// The vendored SuggestBufferSize uses TPerProperties for both, which
	// makes reads error out with RESPONSE_OVERFLOW on drives where
	// HostProperties.MaxIndTokenSize is smaller than
	// TPerProperties.MaxIndTokenSize (commonly the case in practice — the
	// host advertises ~2 KiB, the drive advertises ~64 KiB).
	readChunk, writeChunk uint

	// OnIO, if non-nil, is invoked once per backend MBR_Read or MBR_Write
	// call issued by this MBRFile. See IOTraceFunc.
	OnIO IOTraceFunc
}

// New wraps the given LockingSP session's shadow MBR table as an MBRFile.
// The session must remain valid for the lifetime of the MBRFile — Close() on
// the MBRFile does not close the session.
//
// If the drive does not populate the Locking_MBRTable size descriptor (some
// firmware in the wild leaves column 7 of the Base TableTable row absent or
// zero), New falls back to the Opal-mandated minimum shadow MBR size of
// 256 MiB with granularity 1. A warning is logged so the operator knows the
// real capacity is unknown.
func New(sess *core.Session) (*MBRFile, error) {
	var info table.MBRTableInfo
	queried, err := table.MBR_TableInfo(sess)
	switch {
	case err != nil:
		log.Printf("WARN: MBR_TableInfo failed (%v); falling back to %d-byte shadow MBR with granularity 1",
			err, fallbackInfo.Size)
		info = fallbackInfo
	case queried.Size == 0:
		log.Printf("WARN: drive reported zero-byte shadow MBR; falling back to %d-byte shadow MBR with granularity 1",
			fallbackInfo.Size)
		info = fallbackInfo
	default:
		info = *queried
	}

	// Compute write and read chunk sizes from the matching properties for
	// each direction. SuggestBufferSize bases on TPerProperties (right for
	// writes, wrong for reads on most drives).
	writeChunk := info.SuggestBufferSize(sess)
	readChunk := suggestReadBufferSize(sess, &info)
	if writeChunk == 0 || readChunk == 0 {
		return nil, fmt.Errorf("shadow MBR: SuggestBufferSize returned 0 (read=%d write=%d)",
			readChunk, writeChunk)
	}
	return &MBRFile{sess: sess, info: &info, readChunk: readChunk, writeChunk: writeChunk}, nil
}

// suggestReadBufferSize returns a safe maximum payload length for a single
// MBR_Read call. Mirrors the upstream SuggestBufferSize logic but bases on
// HostProperties (TPer→host direction) and respects the drive-reported
// MaxResponseComPacketSize when present.
//
// 128 B of headroom is reserved for method/sub-packet framing — same as
// SuggestBufferSize and matches sedutil-cli's loadPBA.
func suggestReadBufferSize(s *core.Session, info *table.MBRTableInfo) uint {
	hp := s.ControlSession.HostProperties
	ms := hp.MaxIndTokenSize
	if hp.MaxAggTokenSize > ms {
		ms = hp.MaxAggTokenSize
	}
	if hp.MaxResponseComPacketSize != nil && *hp.MaxResponseComPacketSize > 0 && *hp.MaxResponseComPacketSize < ms {
		ms = *hp.MaxResponseComPacketSize
	}
	if ms <= 128 {
		return 0
	}
	ms -= 128
	if g := uint(info.MandatoryWriteGranularity); g > 1 {
		ms &= ^(g - 1)
	}
	if g := uint(info.RecommendedAccessGranularity); g > 1 {
		ms &= ^(g - 1)
	}
	return ms
}

// Size returns the shadow MBR byte-table size reported by the drive (or
// the fallback if the drive did not report one).
func (m *MBRFile) Size() int64 { return int64(m.info.Size) }

// Info returns the shadow MBR table descriptor (size, write granularity,
// access granularity) — either as reported by the drive, or the fallback
// populated by New() when the drive did not provide one.
func (m *MBRFile) Info() table.MBRTableInfo { return *m.info }

// ChunkSize returns the write chunk size (the historical meaning of this
// method). Provided for compatibility with callers that only care about the
// upload path. Use ReadChunkSize and WriteChunkSize for direction-aware
// reporting.
func (m *MBRFile) ChunkSize() uint { return m.writeChunk }

// ReadChunkSize returns the maximum payload length used for a single
// MBR_Read call. Bounded by HostProperties (TPer→host direction).
func (m *MBRFile) ReadChunkSize() uint { return m.readChunk }

// WriteChunkSize returns the maximum payload length used for a single
// MBR_Write call. Bounded by TPerProperties (host→TPer direction).
func (m *MBRFile) WriteChunkSize() uint { return m.writeChunk }

// Stat implements fs.File. The returned FileInfo reports a regular-file mode
// so go-diskfs treats the backend as a file and not a block device.
func (m *MBRFile) Stat() (fs.FileInfo, error) {
	return mbrFileInfo{size: m.Size()}, nil
}

// Read implements io.Reader using the internal position.
func (m *MBRFile) Read(p []byte) (int, error) {
	n, err := m.ReadAt(p, m.pos)
	m.pos += int64(n)
	return n, err
}

// Close is a no-op. The wrapped session is owned by the caller.
func (m *MBRFile) Close() error { return nil }

// Seek implements io.Seeker.
func (m *MBRFile) Seek(offset int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = m.pos + offset
	case io.SeekEnd:
		abs = m.Size() + offset
	default:
		return 0, fmt.Errorf("shadow MBR: invalid seek whence %d", whence)
	}
	if abs < 0 {
		return 0, fmt.Errorf("shadow MBR: negative seek position %d", abs)
	}
	m.pos = abs
	return abs, nil
}

// ReadAt implements io.ReaderAt. Reads are split into chunks bounded by
// ReadChunkSize so each MBR_Read call fits in one token within the
// negotiated host receive budget.
func (m *MBRFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("shadow MBR: negative offset %d", off)
	}
	if off >= m.Size() {
		return 0, io.EOF
	}
	// Clamp to end-of-table.
	remaining := m.Size() - off
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}

	total := 0
	for total < len(p) {
		end := min(total+int(m.readChunk), len(p))
		callOff := off + int64(total)
		callLen := end - total
		t0 := time.Now()
		n, err := table.MBR_Read(m.sess, p[total:end], uint32(callOff))
		dur := time.Since(t0)
		if m.OnIO != nil {
			m.OnIO("read", callOff, callLen, dur, err)
		}
		total += n
		if err != nil {
			return total, fmt.Errorf("MBR_Read(off=%d, len=%d): %w", callOff, callLen, err)
		}
		if n == 0 {
			return total, io.ErrUnexpectedEOF
		}
	}
	if off+int64(total) >= m.Size() && total < len(p) {
		return total, io.EOF
	}
	return total, nil
}

// WriteAt implements io.WriterAt. Offset and length must be multiples of the
// drive-reported MandatoryWriteGranularity — go-diskfs issues writes aligned
// to the logical sector size (512 B), which is a legal multiple on every
// TCG drive seen in the wild (granularity is typically 1 or 512).
func (m *MBRFile) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("shadow MBR: negative offset %d", off)
	}
	if off+int64(len(p)) > m.Size() {
		return 0, fmt.Errorf("shadow MBR: write beyond table end (off=%d len=%d size=%d)", off, len(p), m.Size())
	}
	gran := m.info.MandatoryWriteGranularity
	if gran > 1 {
		if uint32(off)%gran != 0 || uint32(len(p))%gran != 0 {
			return 0, fmt.Errorf("shadow MBR: unaligned write (off=%d len=%d granularity=%d)", off, len(p), gran)
		}
	}

	total := 0
	for total < len(p) {
		end := min(total+int(m.writeChunk), len(p))
		callOff := off + int64(total)
		callLen := end - total
		t0 := time.Now()
		n, err := table.MBR_Write(m.sess, p[total:end], uint32(callOff))
		dur := time.Since(t0)
		if m.OnIO != nil {
			m.OnIO("write", callOff, callLen, dur, err)
		}
		total += n
		if err != nil {
			return total, fmt.Errorf("MBR_Write(off=%d, len=%d): %w", callOff, callLen, err)
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

// mbrFileInfo is a minimal fs.FileInfo implementation for MBRFile.
type mbrFileInfo struct{ size int64 }

func (i mbrFileInfo) Name() string       { return "shadow-mbr" }
func (i mbrFileInfo) Size() int64        { return i.size }
func (i mbrFileInfo) Mode() os.FileMode  { return 0o600 }
func (i mbrFileInfo) ModTime() time.Time { return time.Time{} }
func (i mbrFileInfo) IsDir() bool        { return false }
func (i mbrFileInfo) Sys() any           { return nil }
