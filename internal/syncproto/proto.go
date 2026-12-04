// Package syncproto is what the sync server and the desktop sync client agree on.
package syncproto

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path"
	"strings"
)

// Entry is one file or folder, at a root-relative slash path with no leading slash.
type Entry struct {
	Path  string `json:"p"`
	Dir   bool   `json:"d,omitempty"`
	Size  int64  `json:"s,omitempty"`
	MTime int64  `json:"m,omitempty"` // unix nanoseconds
	Hash  string `json:"h,omitempty"` // hex sha256; empty for a folder
}

// ManifestLine is one NDJSON row of a manifest; the last row is {"end":true}, so a cut stream shows.
type ManifestLine struct {
	Entry
	End bool `json:"end,omitempty"`
}

// DirMarker stands in for a hash in a delete's expect map, where a folder has none.
const DirMarker = "/"

// TempPrefix starts every in-flight file the sync writes, on either side.
const TempPrefix = ".sdsync-"

// Version must match on both ends; bump it on any change to the wire format.
const Version = 1

// IgnoredName reports names neither side syncs: in-flight writes, lock files, Syncthing's own.
func IgnoredName(name string) bool {
	switch name {
	case ".stfolder", ".stversions", ".stignore":
		return true
	}
	switch {
	case strings.HasPrefix(name, TempPrefix),
		strings.HasPrefix(name, ".syncthing.") && strings.HasSuffix(name, ".tmp"),
		strings.HasPrefix(name, "~syncthing~") && strings.HasSuffix(name, ".tmp"),
		strings.HasPrefix(name, ".upload-") && strings.HasSuffix(name, ".tmp"),
		strings.HasPrefix(name, ".blob-") && strings.HasSuffix(name, ".tmp"),
		strings.HasPrefix(name, ".goutputstream-"),
		strings.HasPrefix(name, ".~lock.") && strings.HasSuffix(name, "#"):
		return true
	}
	return false
}

func HashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// CleanPath normalizes a client-sent path; ok=false for anything that escapes or names the root.
func CleanPath(p string) (string, bool) {
	c := strings.TrimPrefix(path.Clean("/"+p), "/")
	if c == "" || c == "." {
		return "", false
	}
	return c, true
}

// Under is false for dir itself.
func Under(p, dir string) bool {
	return strings.HasPrefix(p, dir+"/")
}
