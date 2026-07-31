// Package journal implements an append-only, memory-mapped order journal.
//
// The journal pre-allocates a fixed-size file (ftruncate) and mmaps it into
// the process address space. Records are appended by writing directly into the
// mapped region at memory speed; the OS kernel flushes dirty pages to disk
// asynchronously (or synchronously on Sync/msync). This bypasses the
// user->kernel syscall overhead of standard file I/O on the hot path.
//
// Record framing (all integers big-endian):
//
//	[length uint32][crc32 uint32][payload ... length bytes]
//
// length is the number of payload bytes. crc32 is the IEEE checksum of the
// payload. A record whose length is 0 marks the logical end of the journal
// (unwritten, zeroed mmap tail), which is how recovery finds the write cursor.
package journal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"syscall"
)

// headerSize is the number of framing bytes preceding each payload:
// 4 bytes length + 4 bytes crc32.
const headerSize = 8

var (
	// ErrFull is returned by Append when the framed record would not fit in
	// the remaining mapped space.
	ErrFull = errors.New("journal: not enough space for record")
	// ErrPayloadTooLarge is returned when a single payload exceeds what a
	// uint32 length prefix can encode.
	ErrPayloadTooLarge = errors.New("journal: payload exceeds max uint32 length")
	// ErrClosed is returned when operating on a closed journal.
	ErrClosed = errors.New("journal: journal is closed")
	// ErrBadSize is returned when the requested size cannot hold any record.
	ErrBadSize = errors.New("journal: size must be greater than header size")
	// ErrEmptyPayload is returned when Append is called with a zero-length
	// payload. A length prefix of 0 is reserved as the end-of-journal
	// sentinel (the zeroed mmap tail), so empty records cannot be encoded.
	ErrEmptyPayload = errors.New("journal: payload must be non-empty")
)

// Journal is an append-only journal backed by a memory-mapped file.
//
// A Journal is NOT safe for concurrent use. In this project the journal is
// owned by a single OrderBook actor goroutine, matching the Actor Model:
// exactly one goroutine ever writes to it, so no locking is required on the
// hot path.
type Journal struct {
	fd     int
	data   []byte // the full mmap region (== size bytes)
	size   int
	cursor int // byte offset at which the next record will be written
	closed bool
}

// Open creates or opens the journal file at path, grows it to exactly size
// bytes, memory-maps it, and positions the write cursor immediately after the
// last valid record already present in the file (0 for a fresh file).
//
// size is the total capacity of the mapped file in bytes and is fixed for the
// lifetime of the mapping.
func Open(path string, size int) (*Journal, error) {
	if size <= headerSize {
		return nil, ErrBadSize
	}

	// Open (create if absent) read/write. 0644: owner rw, others r.
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CREAT, 0o644)
	if err != nil {
		return nil, fmt.Errorf("journal: open %q: %w", path, err)
	}

	// Pre-allocate the file to the fixed size. ftruncate zero-fills any
	// newly added bytes, which is what makes the "length==0 marks EOF"
	// recovery rule work for a fresh file.
	if err := syscall.Ftruncate(fd, int64(size)); err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("journal: ftruncate %q to %d: %w", path, size, err)
	}

	data, err := syscall.Mmap(fd, 0, size,
		syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("journal: mmap %q: %w", path, err)
	}

	j := &Journal{
		fd:   fd,
		data: data,
		size: size,
	}

	// Recover the write cursor by scanning framed records from offset 0 and
	// stopping at the first zero-length or corrupt record.
	j.cursor = scanCursor(data)

	return j, nil
}

// scanCursor walks the framed records in buf and returns the byte offset of
// the first invalid record (length == 0, truncated header/payload, or CRC
// mismatch). That offset is where the next Append should write.
func scanCursor(buf []byte) int {
	off := 0
	n := len(buf)
	for {
		// Need a full header to read the length + crc.
		if off+headerSize > n {
			return off
		}
		length := binary.BigEndian.Uint32(buf[off : off+4])
		if length == 0 {
			// Zeroed tail (or explicit terminator): logical end of journal.
			return off
		}
		crc := binary.BigEndian.Uint32(buf[off+4 : off+8])
		end := off + headerSize + int(length)
		if end > n {
			// Truncated payload: treat as end-of-journal.
			return off
		}
		payload := buf[off+headerSize : end]
		if crc32.ChecksumIEEE(payload) != crc {
			// Corrupt record: stop here so it gets overwritten.
			return off
		}
		off = end
	}
}

// Append writes a single framed record (header + payload) at the current write
// cursor and advances the cursor. It returns ErrFull if the framed record
// would exceed the mapped capacity, leaving the cursor unchanged.
//
// Append does NOT force the data to disk; call Sync for durability.
func (j *Journal) Append(payload []byte) error {
	if j.closed {
		return ErrClosed
	}
	if len(payload) == 0 {
		return ErrEmptyPayload
	}
	if uint64(len(payload)) > uint64(^uint32(0)) {
		return ErrPayloadTooLarge
	}

	need := headerSize + len(payload)
	if j.cursor+need > j.size {
		return ErrFull
	}

	off := j.cursor
	// Write payload first, then the header. Ordering the length write last
	// means a torn write (process crash mid-Append) leaves length==0 at the
	// record start, so recovery treats a half-written record as absent
	// rather than reading a bogus length. (Full crash-consistency also
	// depends on msync; this just avoids the worst tearing case.)
	copy(j.data[off+headerSize:off+need], payload)
	binary.BigEndian.PutUint32(j.data[off+4:off+8], crc32.ChecksumIEEE(payload))
	binary.BigEndian.PutUint32(j.data[off:off+4], uint32(len(payload)))

	j.cursor = off + need
	return nil
}

// Replay scans framed records from offset 0 and returns their payloads in
// order, stopping at the first record whose length is 0 or whose CRC fails
// (the truncation point). The returned slices are copies, safe to retain after
// Close.
func (j *Journal) Replay() ([][]byte, error) {
	if j.closed {
		return nil, ErrClosed
	}

	var out [][]byte
	off := 0
	n := len(j.data)
	for {
		if off+headerSize > n {
			break
		}
		length := binary.BigEndian.Uint32(j.data[off : off+4])
		if length == 0 {
			break
		}
		crc := binary.BigEndian.Uint32(j.data[off+4 : off+8])
		end := off + headerSize + int(length)
		if end > n {
			break
		}
		payload := j.data[off+headerSize : end]
		if crc32.ChecksumIEEE(payload) != crc {
			break
		}
		// Copy: the underlying bytes live in the mmap region and become
		// invalid after Close/munmap.
		cp := make([]byte, length)
		copy(cp, payload)
		out = append(out, cp)
		off = end
	}
	return out, nil
}

// Sync flushes the mapped region to the backing file synchronously (msync with
// MS_SYNC). After Sync returns, all appended records are durable on disk.
func (j *Journal) Sync() error {
	if j.closed {
		return ErrClosed
	}
	if err := msync(j.data); err != nil {
		return fmt.Errorf("journal: msync: %w", err)
	}
	return nil
}

// Close flushes, unmaps the region, and closes the underlying file
// descriptor. The Journal must not be used after Close returns.
func (j *Journal) Close() error {
	if j.closed {
		return nil
	}
	j.closed = true

	var firstErr error
	if err := msync(j.data); err != nil {
		firstErr = fmt.Errorf("journal: msync on close: %w", err)
	}
	if err := syscall.Munmap(j.data); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("journal: munmap: %w", err)
	}
	j.data = nil
	if err := syscall.Close(j.fd); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("journal: close fd: %w", err)
	}
	return firstErr
}

// Cursor returns the current write offset (number of bytes of valid records
// plus framing). Exposed for tests and observability.
func (j *Journal) Cursor() int { return j.cursor }
