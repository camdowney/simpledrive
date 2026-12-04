package syncproto

import (
	"os"
	"runtime"
	"runtime/debug"
	"sync"
)

// BinaryInfo describes the server's own binary, which desktop clients update themselves to.
type BinaryInfo struct {
	Hash    string `json:"hash"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	Version string `json:"version"`
}

// SelfPath is the running binary; on Linux it still reads that after a deploy replaces the file.
func SelfPath() string {
	if runtime.GOOS == "linux" {
		return "/proc/self/exe"
	}
	p, _ := os.Executable()
	return p
}

var self struct {
	once sync.Once
	hash string
	err  error
}

func SelfHash() (string, error) {
	self.once.Do(func() { self.hash, self.err = HashFile(SelfPath()) })
	return self.hash, self.err
}

func Self() (BinaryInfo, error) {
	h, err := SelfHash()
	return BinaryInfo{Hash: h, OS: runtime.GOOS, Arch: runtime.GOARCH, Version: BuildVersion()}, err
}

// BuildVersion is the commit the binary was built from, when go build could read it from git.
func BuildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	rev, dirty := "", false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return "dev"
	}
	if len(rev) > 7 {
		rev = rev[:7]
	}
	if dirty {
		rev += "-modified"
	}
	return rev
}
