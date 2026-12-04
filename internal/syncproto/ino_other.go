//go:build !linux && !darwin

package syncproto

import "os"

func Ino(fi os.FileInfo) uint64 { return 0 }
