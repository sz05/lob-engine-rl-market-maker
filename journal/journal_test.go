package journal

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"path/filepath"
	"testing"
)

const testSize = 1 << 16 // 64 KiB

func TestAppendReplayRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orders.jnl")

	payloads := [][]byte{
		[]byte("order-1: BUY 100 @ 15025"),
		[]byte("order-2: SELL 50 @ 15030"),
		[]byte("order-4: CANCEL 3"),
		bytes.Repeat([]byte{0xAB}, 512),
	}

	j, err := Open(path, testSize)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i, p := range payloads {
		if err := j.Append(p); err != nil {
			t.Fatalf("Append[%d]: %v", i, err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Re-open: cursor must be recovered past the last valid record so a
	// subsequent Append lands after them.
	j2, err := Open(path, testSize)
	if err != nil {
		t.Fatalf("re-Open: %v", err)
	}
	defer j2.Close()

	got, err := j2.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(got) != len(payloads) {
		t.Fatalf("Replay returned %d records, want %d", len(got), len(payloads))
	}
	for i := range payloads {
		if !bytes.Equal(got[i], payloads[i]) {
			t.Fatalf("record %d = %q, want %q", i, got[i], payloads[i])
		}
	}

	// Cursor should equal total framed bytes; appending after re-open must
	// preserve earlier records.
	if err := j2.Append([]byte("order-6: appended after reopen")); err != nil {
		t.Fatalf("Append after reopen: %v", err)
	}
	got2, err := j2.Replay()
	if err != nil {
		t.Fatalf("Replay after append: %v", err)
	}
	if len(got2) != len(payloads)+1 {
		t.Fatalf("after reopen+append got %d records, want %d", len(got2), len(payloads)+1)
	}
}

func TestReplayStopsAtGarbageTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "torn.jnl")

	j, err := Open(path, testSize)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	good := [][]byte{[]byte("valid-A"), []byte("valid-B")}
	for _, p := range good {
		if err := j.Append(p); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	tail := j.Cursor() // byte offset right after the last valid record
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Clobber the bytes right after the last valid record with a plausible
	// but corrupt frame: a non-zero length prefix followed by junk whose CRC
	// will not validate. Replay must ignore this and everything after it.
	j2, err := Open(path, testSize)
	if err != nil {
		t.Fatalf("re-Open: %v", err)
	}
	// Write a bogus frame directly into the mmap region: length=16, wrong crc.
	binary.BigEndian.PutUint32(j2.data[tail:tail+4], 16)
	binary.BigEndian.PutUint32(j2.data[tail+4:tail+8], 0xDEADBEEF)
	copy(j2.data[tail+8:tail+24], bytes.Repeat([]byte{0x99}, 16))

	got, err := j2.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(got) != len(good) {
		t.Fatalf("Replay returned %d records past garbage tail, want %d", len(got), len(good))
	}
	for i := range good {
		if !bytes.Equal(got[i], good[i]) {
			t.Fatalf("record %d = %q, want %q", i, got[i], good[i])
		}
	}
	j2.Close()

	// Re-open once more: recovery must place the cursor at the truncation
	// point (tail), so the next Append overwrites the garbage cleanly.
	j3, err := Open(path, testSize)
	if err != nil {
		t.Fatalf("re-Open 3: %v", err)
	}
	defer j3.Close()
	if j3.Cursor() != tail {
		t.Fatalf("recovered cursor = %d, want %d (truncation point)", j3.Cursor(), tail)
	}
	if err := j3.Append([]byte("valid-C")); err != nil {
		t.Fatalf("Append after recovery: %v", err)
	}
	got3, err := j3.Replay()
	if err != nil {
		t.Fatalf("Replay 3: %v", err)
	}
	want3 := append(append([][]byte{}, good...), []byte("valid-C"))
	if len(got3) != len(want3) {
		t.Fatalf("got %d records, want %d", len(got3), len(want3))
	}
	for i := range want3 {
		if !bytes.Equal(got3[i], want3[i]) {
			t.Fatalf("record %d = %q, want %q", i, got3[i], want3[i])
		}
	}
}

func TestReplayStopsAtZeroLengthRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "zero.jnl")
	j, err := Open(path, testSize)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer j.Close()

	if err := j.Append([]byte("only-one")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	// The mmap tail is already zero-filled by ftruncate, so the record after
	// "only-one" has length prefix 0 and Replay must stop there.
	got, err := j.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(got) != 1 || !bytes.Equal(got[0], []byte("only-one")) {
		t.Fatalf("Replay = %v, want one record %q", got, "only-one")
	}
}

func TestAppendPastCapacityErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "small.jnl")

	// Room for exactly one 10-byte payload: headerSize + 10 + a little slack
	// that is smaller than a second frame.
	size := headerSize + 10 + 4
	j, err := Open(path, size)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer j.Close()

	p := bytes.Repeat([]byte{0x01}, 10)
	if err := j.Append(p); err != nil {
		t.Fatalf("first Append should fit: %v", err)
	}
	// Second append needs headerSize+10 = 18 bytes, only 4 remain.
	if err := j.Append(p); err != ErrFull {
		t.Fatalf("second Append error = %v, want ErrFull", err)
	}
	// Cursor must be unchanged after the failed append.
	if j.Cursor() != headerSize+10 {
		t.Fatalf("cursor moved after failed append: %d", j.Cursor())
	}
	// A zero-length payload is rejected outright (reserved as EOF sentinel).
	if err := j.Append(nil); err != ErrEmptyPayload {
		t.Fatalf("zero-len Append error = %v, want ErrEmptyPayload", err)
	}
}

func TestOpenRejectsTinySize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tiny.jnl")
	if _, err := Open(path, headerSize); err != ErrBadSize {
		t.Fatalf("Open tiny size error = %v, want ErrBadSize", err)
	}
}

func TestSyncAndClosedGuards(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sync.jnl")
	j, err := Open(path, testSize)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := j.Append([]byte("durable")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := j.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Operations after Close must be guarded, not panic.
	if err := j.Append([]byte("x")); err != ErrClosed {
		t.Fatalf("Append after Close = %v, want ErrClosed", err)
	}
	if _, err := j.Replay(); err != ErrClosed {
		t.Fatalf("Replay after Close = %v, want ErrClosed", err)
	}
	if err := j.Sync(); err != ErrClosed {
		t.Fatalf("Sync after Close = %v, want ErrClosed", err)
	}
	// Double Close is a no-op.
	if err := j.Close(); err != nil {
		t.Fatalf("double Close = %v, want nil", err)
	}
}

// TestCrcValidation confirms a flipped payload byte (with an otherwise valid
// length header) is caught by the CRC check and truncates Replay.
func TestCrcValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crc.jnl")
	j, err := Open(path, testSize)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := j.Append([]byte("first")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	second := []byte("second-record")
	if err := j.Append(second); err != nil {
		t.Fatalf("Append: %v", err)
	}
	// Sanity: the second frame's CRC currently matches.
	off := headerSize + len("first")
	crc := binary.BigEndian.Uint32(j.data[off+4 : off+8])
	if crc != crc32.ChecksumIEEE(second) {
		t.Fatalf("precondition: stored crc mismatch")
	}
	// Corrupt one payload byte of the second record without touching length/crc.
	j.data[off+headerSize] ^= 0xFF

	got, err := j.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(got) != 1 || !bytes.Equal(got[0], []byte("first")) {
		t.Fatalf("Replay after corruption = %v, want [\"first\"]", got)
	}
	j.Close()
}
