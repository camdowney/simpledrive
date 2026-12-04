package syncclient

import (
	"bufio"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"simpledrive/internal/syncproto"
)

// settleTime holds back a file modified this recently: it is likely still being written.
var settleTime = 2 * time.Second

const stillWriting = "still being written"

// staleTemp is how old an abandoned in-flight download gets before a scan clears it.
const staleTemp = 24 * time.Hour

// .sdignore: a pattern with a slash matches from the top, one without matches at any depth.
type ignorer struct {
	names []string
	paths []string
}

func loadIgnore(root string) *ignorer {
	ig := &ignorer{}
	f, err := os.Open(filepath.Join(root, ".sdignore"))
	if err != nil {
		return ig
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSuffix(line, "/")
		if strings.Contains(line, "/") {
			ig.paths = append(ig.paths, strings.TrimPrefix(line, "/"))
		} else {
			ig.names = append(ig.names, line)
		}
	}
	return ig
}

func (ig *ignorer) ignored(rel string) bool {
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		if syncproto.IgnoredName(part) {
			return true
		}
		for _, pat := range ig.names {
			if ok, _ := path.Match(pat, part); ok {
				return true
			}
		}
		prefix := strings.Join(parts[:i+1], "/")
		for _, pat := range ig.paths {
			if ok, _ := path.Match(pat, prefix); ok {
				return true
			}
		}
	}
	return false
}

type localScan struct {
	entries map[string]syncproto.Entry
	fp      map[string]localRec
	// hold names paths this pass must not touch on either side: mid-write, unreadable, or a link.
	hold map[string]string
	dirs []string
}

func (ls *localScan) held(p string) bool {
	for {
		if _, ok := ls.hold[p]; ok {
			return true
		}
		i := strings.LastIndexByte(p, '/')
		if i < 0 {
			return false
		}
		p = p[:i]
	}
}

func fingerprint(fi os.FileInfo) localRec {
	return localRec{Size: fi.Size(), MTime: fi.ModTime().UnixNano(), Ino: syncproto.Ino(fi)}
}

func (r localRec) sameStat(o localRec) bool {
	return r.Size == o.Size && r.MTime == o.MTime && r.Ino == o.Ino
}

func scanLocal(root string, prev map[string]localRec, ig *ignorer) (*localScan, error) {
	ls := &localScan{
		entries: map[string]syncproto.Entry{},
		fp:      map[string]localRec{},
		hold:    map[string]string{},
		dirs:    []string{root},
	}
	now := time.Now()
	err := filepath.WalkDir(root, func(abs string, d fs.DirEntry, err error) error {
		if abs == root {
			return err
		}
		rel := filepath.ToSlash(strings.TrimPrefix(abs, root+string(filepath.Separator)))
		if err != nil {
			ls.hold[rel] = err.Error()
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, syncproto.TempPrefix) && !d.IsDir() {
			if strings.HasSuffix(name, ".tmp") {
				if fi, err := d.Info(); err == nil && now.Sub(fi.ModTime()) > staleTemp {
					os.Remove(abs)
				}
			}
			return nil
		}
		if ig.ignored(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			ls.hold[rel] = "symlink"
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			ls.hold[rel] = err.Error()
			return nil
		}
		if fi.IsDir() {
			ls.entries[rel] = syncproto.Entry{Path: rel, Dir: true, MTime: fi.ModTime().UnixNano()}
			ls.dirs = append(ls.dirs, abs)
			return nil
		}
		if !fi.Mode().IsRegular() {
			ls.hold[rel] = "not a regular file"
			return nil
		}
		rec := fingerprint(fi)
		if old, ok := prev[rel]; ok && old.sameStat(rec) {
			rec.Hash = old.Hash
		} else {
			if now.Sub(fi.ModTime()) < settleTime {
				ls.hold[rel] = stillWriting
				return nil
			}
			h, err := syncproto.HashFile(abs)
			if err != nil {
				ls.hold[rel] = err.Error()
				return nil
			}
			after, err := os.Lstat(abs)
			if err != nil || !fingerprint(after).sameStat(rec) {
				ls.hold[rel] = stillWriting
				return nil
			}
			rec.Hash = h
		}
		ls.fp[rel] = rec
		ls.entries[rel] = syncproto.Entry{Path: rel, Size: rec.Size, MTime: rec.MTime, Hash: rec.Hash}
		return nil
	})
	return ls, err
}

// A nil want means nothing should be there.
func unchanged(root, rel string, want *syncproto.Entry, fp localRec) bool {
	fi, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
	switch {
	case want == nil:
		return os.IsNotExist(err)
	case err != nil:
		return false
	case want.Dir:
		return fi.IsDir()
	}
	return fi.Mode().IsRegular() && fingerprint(fi).sameStat(fp)
}
