package syncclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"simpledrive/internal/syncproto"
)

const chunkSize = 8 << 20

// markerName starts with TempPrefix, so neither side ever syncs it.
const markerName = syncproto.TempPrefix + "folder"

type syncer struct {
	cfg  *Config
	api  *api
	st   *state
	root string
	dirs []string // every local folder at the last scan, for the watcher

	// Per pass: what the scan and the manifest saw.
	ls     *localScan
	remote map[string]syncproto.Entry

	reported map[string]string // skipped paths already logged, so each is said once
	settling bool              // the last pass held back a file mid-write; look again soon
	rep      reporter
}

func newSyncer(cfg *Config, statePath string) (*syncer, error) {
	st, err := loadState(cfg, statePath)
	if err != nil {
		return nil, fmt.Errorf("reading sync state: %w", err)
	}
	return &syncer{cfg: cfg, api: newAPI(cfg.Server, cfg.Token), st: st, root: cfg.Dir, reported: map[string]string{}, rep: logReporter{}}, nil
}

func (s *syncer) abs(rel string) string { return filepath.Join(s.root, filepath.FromSlash(rel)) }

// A pass's own results, like a conflict copy, are only picked up by the pass after it.
func (s *syncer) settle(ctx context.Context) error {
	for i := 0; i < 5; i++ {
		progress, err := s.pass(ctx)
		if err != nil || progress == 0 {
			return err
		}
	}
	return nil
}

// pass does one full compare-and-apply and returns how many operations succeeded.
func (s *syncer) pass(ctx context.Context) (int, error) {
	fi, err := os.Stat(s.root)
	if err != nil || !fi.IsDir() {
		// An unmounted disk must never read as every file having been deleted.
		return 0, fmt.Errorf("sync folder %s is not there; not syncing", s.root)
	}
	ig := loadIgnore(s.root)
	ls, err := scanLocal(s.root, s.st.Local, ig)
	if err != nil {
		return 0, err
	}
	s.ls, s.dirs = ls, ls.dirs
	s.st.Local = ls.fp
	if err := s.st.save(); err != nil {
		return 0, err
	}

	remote, _, err := s.api.manifest(ctx)
	if err != nil {
		return 0, err
	}
	for p := range remote {
		if ig.ignored(p) {
			delete(remote, p)
		}
	}
	s.remote = remote

	hold := func(p string) bool { return ls.held(p) || ig.ignored(p) }
	synced := 0
	for p := range s.st.Base {
		if !hold(p) {
			synced++
		}
	}
	if err := s.checkMarker(synced); err != nil {
		return 0, err
	}
	if synced > 0 && len(remote) == 0 {
		return 0, fmt.Errorf("the server's drive is empty but %d items were synced before; refusing to "+
			"delete them all here. Check the server's root_dir", synced)
	}

	ops, settled := plan(ls.entries, remote, s.st.Base, hold)
	for _, p := range settled {
		if r, ok := remote[p]; ok {
			s.st.Base[p] = r
		} else {
			delete(s.st.Base, p)
		}
	}
	orderOps(ops)

	done := 0
	defer s.rep.progress(0, 0)
	for i, o := range ops {
		if err := ctx.Err(); err != nil {
			s.st.save()
			return done, err
		}
		s.rep.progress(i, len(ops))
		if err := s.exec(ctx, o); err != nil {
			s.rep.event(Event{Op: o.kind.String(), Path: o.path, To: o.to, Err: err.Error()})
		} else {
			if o.kind != opConflict {
				s.rep.event(Event{Op: o.kind.String(), Path: o.path, To: o.to})
			}
			done++
		}
		s.rep.transfer(nil)
		if i%50 == 49 {
			s.st.save()
		}
	}
	s.settling = false
	for p, why := range ls.hold {
		if why == stillWriting {
			s.settling = true
		}
		if why != stillWriting && s.reported[p] != why {
			s.reported[p] = why
			s.rep.event(Event{Op: "skipped", Path: p, Err: why})
		}
	}
	return done, s.st.save()
}

// An unmounted disk leaves an empty mount point, which would read as every file deleted.
func (s *syncer) checkMarker(synced int) error {
	marker := filepath.Join(s.root, markerName)
	if _, err := os.Lstat(marker); err == nil {
		return nil
	}
	if synced > 0 {
		return fmt.Errorf("%s is missing its %s marker, so it may not be the folder that was synced "+
			"(is the disk mounted?). If it is, create the marker with `touch %s` and run again",
			s.root, markerName, marker)
	}
	return os.WriteFile(marker, []byte("This folder is kept in sync by simpledrive. Don't delete this file.\n"), 0o644)
}

func (s *syncer) exec(ctx context.Context, o op) error {
	switch o.kind {
	case opDownload:
		return s.download(ctx, o.path, o.remote, o.local)
	case opUpload:
		return s.upload(ctx, o.path, o.local, o.base)
	case opLocalMkdir:
		if err := os.MkdirAll(s.abs(o.path), 0o755); err != nil {
			return err
		}
		s.st.Base[o.path] = *o.remote
		return nil
	case opRemoteMkdir:
		if err := s.api.mkdir(ctx, o.path); err != nil {
			return err
		}
		s.st.Base[o.path] = syncproto.Entry{Path: o.path, Dir: true}
		return nil
	case opLocalDelete:
		return s.localDelete(ctx, o)
	case opRemoteDelete:
		return s.remoteDelete(ctx, o)
	case opLocalMove:
		return s.localMove(o)
	case opRemoteMove:
		return s.remoteMove(ctx, o)
	case opConflict:
		return s.conflict(ctx, o)
	}
	return fmt.Errorf("unknown op %d", o.kind)
}

func (s *syncer) forget(p string) {
	delete(s.st.Base, p)
	for q := range s.st.Base {
		if syncproto.Under(q, p) {
			delete(s.st.Base, q)
		}
	}
}

func (s *syncer) stillLocal(p string, want *syncproto.Entry) bool {
	return unchanged(s.root, p, want, s.ls.fp[p])
}

// The swap-in waits on the hash matching and the local file not having changed mid-transfer.
func (s *syncer) download(ctx context.Context, p string, r, want *syncproto.Entry) error {
	abs := s.abs(p)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(p + "\x00" + r.Hash))
	tmp := filepath.Join(filepath.Dir(abs), syncproto.TempPrefix+hex.EncodeToString(sum[:8])+".tmp")
	f, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	h := sha256.New()
	have, err := io.Copy(h, f)
	if err != nil {
		f.Close()
		return err
	}
	if have > r.Size {
		have = 0
	}
	got, err := s.fetchInto(ctx, f, h, p, have, r.Size)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if got != r.Hash {
		os.Remove(tmp)
		return errors.New("changed on the server mid-download; will retry")
	}
	t := time.Unix(0, r.MTime)
	os.Chtimes(tmp, t, t)
	if !s.stillLocal(p, want) {
		os.Remove(tmp)
		return errors.New("changed here mid-download; will retry")
	}
	if err := os.Rename(tmp, abs); err != nil {
		return err
	}
	if fi, err := os.Lstat(abs); err == nil {
		rec := fingerprint(fi)
		rec.Hash = got
		s.st.Local[p] = rec
	}
	s.st.Base[p] = *r
	return nil
}

func (s *syncer) fetchInto(ctx context.Context, f *os.File, h hash.Hash, p string, have, size int64) (string, error) {
	resp, err := s.api.download(ctx, p, have)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		// The server sent the whole file: the partial bytes were stale, so start over.
		have = 0
		h.Reset()
	}
	if err := f.Truncate(have); err != nil {
		return "", err
	}
	if _, err := f.Seek(have, io.SeekStart); err != nil {
		return "", err
	}
	pw := &progressWriter{rep: s.rep, t: Transfer{Op: "download", Path: p, Done: have, Total: size}}
	if _, err := io.Copy(io.MultiWriter(f, h, pw), resp.Body); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// upload sends the file in resumable chunks, then commits it over base in one step.
func (s *syncer) upload(ctx context.Context, p string, l *syncproto.Entry, base string) error {
	abs := s.abs(p)
	sum := sha256.Sum256([]byte(s.cfg.Device + "\x00" + p + "\x00" + l.Hash))
	id := hex.EncodeToString(sum[:16])

	f, err := os.Open(abs)
	if err != nil {
		return err
	}
	defer f.Close()
	off, err := s.api.uploadOffset(ctx, id)
	if err != nil {
		return err
	}
	buf := make([]byte, chunkSize)
	for first := true; first || off < l.Size; first = false {
		n, err := f.ReadAt(buf, off)
		if err != nil && err != io.EOF {
			return err
		}
		if off, err = s.api.uploadChunk(ctx, id, off, buf[:n]); err != nil {
			return err
		}
		s.rep.transfer(&Transfer{Op: "upload", Path: p, Done: off, Total: l.Size})
		if n == 0 && off < l.Size {
			return errors.New("file shrank while uploading; will retry")
		}
	}
	if !s.stillLocal(p, l) {
		return errors.New("changed here mid-upload; will retry")
	}
	e, err := s.api.commit(ctx, id, p, base, l.Hash, l.MTime)
	if err != nil {
		return err
	}
	s.st.Base[p] = e
	return nil
}

func (s *syncer) localDelete(ctx context.Context, o op) error {
	abs := s.abs(o.path)
	if !o.local.Dir {
		if !s.stillLocal(o.path, o.local) {
			return errors.New("changed here since the scan; kept")
		}
		if err := discard(abs); err != nil {
			return err
		}
		s.forget(o.path)
		return nil
	}
	if len(o.children) > 0 {
		if s.localTreeIntact(o) {
			if err := discard(abs); err != nil {
				return err
			}
			s.forget(o.path)
			return nil
		}
		return s.fallback(ctx, o)
	}
	if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
		// It holds something the sync doesn't cover; keep it, and let the next pass put it back.
		s.forget(o.path)
		return fmt.Errorf("kept: it holds files that aren't synced")
	}
	s.forget(o.path)
	return nil
}

// localTreeIntact reports whether the folder holds exactly what the plan expects to trash.
func (s *syncer) localTreeIntact(o op) bool {
	abs := s.abs(o.path)
	n := 0
	ok := true
	filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			ok = false
			return filepath.SkipAll
		}
		if p == abs {
			return nil
		}
		rel := o.path + "/" + filepath.ToSlash(strings.TrimPrefix(p, abs+string(filepath.Separator)))
		if _, want := o.expect[rel]; !want {
			ok = false
			return filepath.SkipAll
		}
		n++
		e := s.ls.entries[rel]
		if !unchanged(s.root, rel, &e, s.ls.fp[rel]) {
			ok = false
			return filepath.SkipAll
		}
		return nil
	})
	return ok && n == len(o.expect)
}

// fallback replays a collapsed folder delete item by item, then the now-empty folder itself.
func (s *syncer) fallback(ctx context.Context, o op) error {
	kids := append([]op(nil), o.children...)
	orderOps(kids)
	for _, k := range kids {
		if err := s.exec(ctx, k); err != nil {
			s.rep.event(Event{Op: k.kind.String(), Path: k.path, To: k.to, Err: err.Error()})
		}
	}
	o.children, o.expect = nil, map[string]string{}
	return s.exec(ctx, o)
}

func (s *syncer) remoteDelete(ctx context.Context, o op) error {
	err := s.api.remove(ctx, o.path, o.base, o.expect)
	switch {
	case err == nil:
		s.forget(o.path)
		return nil
	case !errors.Is(err, errConflict):
		return err
	case len(o.children) > 0:
		return s.fallback(ctx, o)
	case o.remote != nil && o.remote.Dir:
		// Something new landed in the folder on the server; the next pass brings the folder back.
		s.forget(o.path)
		return errors.New("kept: the server's copy holds files this device hasn't seen")
	}
	return err
}

// localMove replays a remote rename instead of downloading the same bytes again.
func (s *syncer) localMove(o op) error {
	if !s.stillLocal(o.path, o.local) || !s.stillLocal(o.to, nil) {
		return errors.New("changed here since the scan; will retry")
	}
	dst := s.abs(o.to)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Rename(s.abs(o.path), dst); err != nil {
		return err
	}
	if rec, ok := s.st.Local[o.path]; ok {
		delete(s.st.Local, o.path)
		s.st.Local[o.to] = rec
	}
	delete(s.st.Base, o.path)
	s.st.Base[o.to] = *o.remote
	return nil
}

// remoteMove replays a local rename, or with no target, moves a remote file aside for a conflict.
func (s *syncer) remoteMove(ctx context.Context, o op) error {
	if o.to == "" {
		to := s.conflictName(o.path)
		return s.api.move(ctx, o.path, to, o.base)
	}
	if err := s.api.move(ctx, o.path, o.to, o.base); err != nil {
		return err
	}
	delete(s.st.Base, o.path)
	e := *o.local
	e.Path = o.to
	s.st.Base[o.to] = e
	return nil
}

// The local file steps aside under a conflict name, which the next pass uploads.
func (s *syncer) conflict(ctx context.Context, o op) error {
	if !s.stillLocal(o.path, o.local) {
		return errors.New("changed here since the scan; will retry")
	}
	aside := s.conflictName(o.path)
	if err := os.Rename(s.abs(o.path), s.abs(aside)); err != nil {
		return err
	}
	if rec, ok := s.st.Local[o.path]; ok {
		delete(s.st.Local, o.path)
		s.st.Local[aside] = rec
	}
	s.rep.event(Event{Op: "conflict", Path: o.path, To: aside})
	if o.remote == nil {
		return nil
	}
	return s.download(ctx, o.path, o.remote, nil)
}

// e.g. "notes (conflict 2026-12-04 153000 desktop).md", free on both sides.
func (s *syncer) conflictName(p string) string {
	dir, name := path.Split(p)
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if stem == "" {
		stem, ext = name, ""
	}
	tag := time.Now().Format("2006-01-02 150405") + " " + s.cfg.Device
	for i := 1; ; i++ {
		suffix := ""
		if i > 1 {
			suffix = fmt.Sprintf(" %d", i)
		}
		cand := dir + stem + " (conflict " + tag + suffix + ")" + ext
		_, onRemote := s.remote[cand]
		if _, err := os.Lstat(s.abs(cand)); os.IsNotExist(err) && !onRemote {
			return cand
		}
	}
}
