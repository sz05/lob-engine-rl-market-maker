//go:build linux

package journal

import (
	"syscall"
	"unsafe"
)

// msync flushes the mapped region backing buf to its file (MS_SYNC = blocking).
//
// The Go standard library does not export syscall.Msync on Linux, so we invoke
// the syscall directly against the slice's backing array. buf must be a live
// mmap region.
func msync(buf []byte) error {
	if len(buf) == 0 {
		return nil
	}
	_, _, errno := syscall.Syscall(
		syscall.SYS_MSYNC,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		uintptr(syscall.MS_SYNC),
	)
	if errno != 0 {
		return errno
	}
	return nil
}
