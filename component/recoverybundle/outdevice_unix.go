//go:build unix

package recoverybundle

import (
	"os"
	"syscall"
)

// statDevice is the device the file system holding path is on, and whether
// the system said. Open compares --out's with its parent's (checkOutDir).
func statDevice(path string) (uint64, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	// Dev is int32 on Darwin and uint64 on Linux; only equality is asked.
	return uint64(st.Dev), true
}
