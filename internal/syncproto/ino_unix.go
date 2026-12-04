//go:build linux || darwin

package syncproto

import (
	"os"
	"syscall"
)

// Ino joins size and mtime in a fingerprint, so a replace-by-rename never reads as unchanged.
func Ino(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Ino)
	}
	return 0
}
