package handler

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"simpledrive/internal/syncproto"
)

// syncWaitTimeout stays under the 60s read timeout common reverse proxies default to.
const syncWaitTimeout = 50 * time.Second

// hashRec caches a file's hash against the stat fingerprint it was taken at.
type hashRec struct {
	Size  int64  `json:"s"`
	MTime int64  `json:"m"`
	Ino   uint64 `json:"i"`
	Hash  string `json:"h"`
}

// syncState is the server half of sync: the hash cache and the change signal clients long-poll.
type syncState struct {
	mu     sync.Mutex
	loaded bool
	dirty  bool
	hashes map[string]hashRec // root-relative slash path -> rec

	genMu sync.Mutex
	gen   uint64
	genCh chan struct{} // closed and replaced on every bump

	// Serializes the check-then-write of every sync mutation, so two preconditions can't interleave.
	opMu sync.Mutex
}

func (s *server) bumpSyncGen() {
	st := &s.syncSt
	st.genMu.Lock()
	st.gen++
	if st.genCh != nil {
		close(st.genCh)
	}
	st.genCh = make(chan struct{})
	st.genMu.Unlock()
}

func (s *server) syncGen() (uint64, <-chan struct{}) {
	st := &s.syncSt
	st.genMu.Lock()
	defer st.genMu.Unlock()
	if st.genCh == nil {
		st.genCh = make(chan struct{})
	}
	return st.gen, st.genCh
}

// The gen is a hint, so a spurious bump costs a client one empty sync pass and nothing more.
func (s *server) bumpOnWrite(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			return
		}
		p := r.URL.Path
		if p == "/api/files/zip" || p == "/api/sync/login" {
			return
		}
		if strings.HasPrefix(p, "/api/files/") || strings.HasPrefix(p, "/api/media/") ||
			strings.HasPrefix(p, "/api/trash/") || strings.HasPrefix(p, "/api/vault/") || strings.HasPrefix(p, "/api/sync/") {
			s.bumpSyncGen()
		}
	})
}

func (s *server) loadHashesLocked() {
	if s.syncSt.loaded {
		return
	}
	s.syncSt.loaded = true
	s.syncSt.hashes = map[string]hashRec{}
	if b, err := os.ReadFile(s.cfg.SyncHashPath); err == nil {
		// A corrupt cache only costs a rehash.
		json.Unmarshal(b, &s.syncSt.hashes)
	}
}

func (s *server) saveHashes() {
	s.syncSt.mu.Lock()
	if !s.syncSt.dirty {
		s.syncSt.mu.Unlock()
		return
	}
	b, err := json.Marshal(s.syncSt.hashes)
	s.syncSt.dirty = false
	s.syncSt.mu.Unlock()
	if err != nil {
		return
	}
	if err := writeFileAtomic(s.cfg.SyncHashPath, b); err != nil {
		log.Printf("sync: saving hash cache: %v", err)
	}
}

func (s *server) fileHash(rel, abs string, fi os.FileInfo) (string, error) {
	rec := hashRec{Size: fi.Size(), MTime: fi.ModTime().UnixNano(), Ino: syncproto.Ino(fi)}
	s.syncSt.mu.Lock()
	s.loadHashesLocked()
	if c, ok := s.syncSt.hashes[rel]; ok && c.Size == rec.Size && c.MTime == rec.MTime && c.Ino == rec.Ino {
		s.syncSt.mu.Unlock()
		return c.Hash, nil
	}
	s.syncSt.mu.Unlock()

	h, err := syncproto.HashFile(abs)
	if err != nil {
		return "", err
	}
	// A file written to while it hashed gives a hash of neither version; serve it, don't keep it.
	if after, err := os.Lstat(abs); err == nil && after.Size() == rec.Size && after.ModTime().UnixNano() == rec.MTime {
		rec.Hash = h
		s.rememberHash(rel, rec)
	}
	return h, nil
}

func (s *server) rememberHash(rel string, rec hashRec) {
	s.syncSt.mu.Lock()
	s.loadHashesLocked()
	s.syncSt.hashes[rel] = rec
	s.syncSt.dirty = true
	s.syncSt.mu.Unlock()
}

// Skips mounts and the trash and upload dirs: sync covers only the files the manifest lists.
func (s *server) syncPath(p string) (rel, abs string, err error) {
	rel, ok := syncproto.CleanPath(p)
	if !ok {
		return "", "", errors.New("bad path")
	}
	first, _, _ := strings.Cut(rel, "/")
	if first == trashDirName || first == uploadsDirName {
		return "", "", errors.New("bad path")
	}
	abs = filepath.Join(s.cfg.RootDir, filepath.FromSlash(rel))
	// Unlike safePath, the parent may not exist yet: a move lands in folders it creates.
	for p := abs; ; p = filepath.Dir(p) {
		real, err := filepath.EvalSymlinks(p)
		if err == nil {
			if !s.underRoot(real) {
				return "", "", errors.New("path traversal rejected")
			}
			return rel, abs, nil
		}
		if !os.IsNotExist(err) || p == s.cfg.RootDir {
			return "", "", errors.New("path error")
		}
	}
}

func (s *server) syncEntry(rel, abs string) (*syncproto.Entry, error) {
	fi, err := os.Lstat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	e := &syncproto.Entry{Path: rel, MTime: fi.ModTime().UnixNano()}
	switch {
	case fi.IsDir():
		e.Dir = true
	case fi.Mode().IsRegular():
		e.Size = fi.Size()
		if e.Hash, err = s.fileHash(rel, abs, fi); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("not a regular file")
	}
	return e, nil
}

// syncManifestHandler — GET /api/sync/manifest, as NDJSON so a big drive streams.
func (s *server) syncManifestHandler(w http.ResponseWriter, r *http.Request) {
	gen, _ := s.syncGen()
	h := w.Header()
	h.Set("Content-Type", "application/x-ndjson")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Sync-Gen", strconv.FormatUint(gen, 10))
	h.Set("X-Sync-Version", strconv.Itoa(syncproto.Version))

	bw := bufio.NewWriterSize(w, 32<<10)
	enc := json.NewEncoder(bw)
	flusher, _ := w.(http.Flusher)
	lastFlush := time.Now()
	seen := map[string]bool{}
	root := s.cfg.RootDir

	walkErr := filepath.WalkDir(root, func(abs string, d fs.DirEntry, err error) error {
		if err := r.Context().Err(); err != nil {
			return err
		}
		if abs == root {
			return err
		}
		if err != nil {
			// One unreadable folder must not read as everything in it being deleted.
			return err
		}
		rel := filepath.ToSlash(strings.TrimPrefix(abs, root+string(filepath.Separator)))
		name := d.Name()
		if d.IsDir() && (rel == trashDirName || rel == uploadsDirName) {
			return filepath.SkipDir
		}
		if syncproto.IgnoredName(name) || d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		e := syncproto.Entry{Path: rel, MTime: fi.ModTime().UnixNano()}
		switch {
		case fi.IsDir():
			e.Dir = true
		case fi.Mode().IsRegular():
			e.Size = fi.Size()
			hash, err := s.fileHash(rel, abs, fi)
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			e.Hash = hash
			seen[rel] = true
		default:
			return nil
		}
		if err := enc.Encode(syncproto.ManifestLine{Entry: e}); err != nil {
			return err
		}
		if flusher != nil && time.Since(lastFlush) > time.Second {
			bw.Flush()
			flusher.Flush()
			lastFlush = time.Now()
		}
		return nil
	})
	if walkErr != nil {
		// No end line: the client must treat a cut manifest as unknown, never as deletions.
		log.Printf("sync: manifest: %v", walkErr)
		bw.Flush()
		return
	}
	enc.Encode(syncproto.ManifestLine{End: true})
	bw.Flush()

	s.syncSt.mu.Lock()
	for rel := range s.syncSt.hashes {
		if !seen[rel] {
			delete(s.syncSt.hashes, rel)
			s.syncSt.dirty = true
		}
	}
	s.syncSt.mu.Unlock()
	s.saveHashes()
}

// syncWaitHandler — GET /api/sync/wait?gen=N, a long-poll for any change past gen N.
func (s *server) syncWaitHandler(w http.ResponseWriter, r *http.Request) {
	gen, ch := s.syncGen()
	if want, err := strconv.ParseUint(r.URL.Query().Get("gen"), 10, 64); err == nil && want == gen {
		select {
		case <-ch:
		case <-time.After(syncWaitTimeout):
		case <-r.Context().Done():
			return
		}
		gen, _ = s.syncGen()
	}
	writeJSON(w, http.StatusOK, map[string]uint64{"gen": gen})
}

// syncFileHandler — GET /api/sync/file?path=  serves the bytes, with Range for resumed downloads.
func (s *server) syncFileHandler(w http.ResponseWriter, r *http.Request) {
	_, abs, err := s.syncPath(r.URL.Query().Get("path"))
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		jsonErr(w, "not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		jsonErr(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Sync-MTime", strconv.FormatInt(fi.ModTime().UnixNano(), 10))
	http.ServeContent(w, r, "", fi.ModTime(), f)
}

func (s *server) syncPartPath(id string) (string, bool) {
	if len(id) < 16 || len(id) > 128 {
		return "", false
	}
	sum := sha256.Sum256([]byte("sync\x00" + id))
	return filepath.Join(s.uploadsDir(), "sync-"+hex.EncodeToString(sum[:])+".part"), true
}

// syncUploadHandler — GET /api/sync/upload?id= gives the resume offset; POST appends at offset.
func (s *server) syncUploadHandler(w http.ResponseWriter, r *http.Request) {
	part, ok := s.syncPartPath(r.URL.Query().Get("id"))
	if !ok {
		jsonErr(w, "bad upload id", http.StatusBadRequest)
		return
	}
	mu := s.partLock(part)
	mu.Lock()
	defer mu.Unlock()

	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]int64{"offset": partSize(part)})
		return
	case http.MethodPost:
	default:
		jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err != nil || offset < 0 {
		jsonErr(w, "bad offset", http.StatusBadRequest)
		return
	}
	have := partSize(part)
	if offset != have {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "offset mismatch", "offset": have})
		return
	}
	if err := os.MkdirAll(s.uploadsDir(), 0o755); err != nil {
		jsonErr(w, "write error", http.StatusInternalServerError)
		return
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		jsonErr(w, "write error", http.StatusInternalServerError)
		return
	}
	n, copyErr := io.Copy(f, http.MaxBytesReader(w, r.Body, maxChunkBytes))
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		os.Truncate(part, have)
		jsonErr(w, "write error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"offset": have + n})
}

// A base of "" means the client saw nothing there.
func (s *server) hashMatches(rel, abs, base string) (bool, *syncproto.Entry, error) {
	cur, err := s.syncEntry(rel, abs)
	if err != nil {
		return false, nil, err
	}
	switch {
	case cur == nil:
		return base == "", nil, nil
	case cur.Dir:
		return base == syncproto.DirMarker, cur, nil
	}
	return cur.Hash == base, cur, nil
}

func conflict(w http.ResponseWriter, cur *syncproto.Entry) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": "changed on the server", "current": cur})
}

// syncCommitHandler — POST /api/sync/commit. Lands an upload only over the version base names.
func (s *server) syncCommitHandler(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID    string `json:"id"`
		Path  string `json:"path"`
		Base  string `json:"base"`
		Hash  string `json:"hash"`
		MTime int64  `json:"mtime"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, "bad request", http.StatusBadRequest)
		return
	}
	rel, abs, err := s.syncPath(body.Path)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	part, ok := s.syncPartPath(body.ID)
	if !ok {
		jsonErr(w, "bad upload id", http.StatusBadRequest)
		return
	}
	mu := s.partLock(part)
	mu.Lock()
	defer mu.Unlock()

	s.syncSt.opMu.Lock()
	defer s.syncSt.opMu.Unlock()

	match, cur, err := s.hashMatches(rel, abs, body.Base)
	if err != nil {
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}
	// A retry whose first commit landed but whose answer was lost finds its own bytes in place.
	if cur != nil && !cur.Dir && cur.Hash == body.Hash {
		os.Remove(part)
		s.dropPartLock(part)
		writeJSON(w, http.StatusOK, cur)
		return
	}
	if !match {
		conflict(w, cur)
		return
	}
	got, err := syncproto.HashFile(part)
	if err != nil || got != body.Hash {
		os.Remove(part)
		s.dropPartLock(part)
		jsonErr(w, "upload is incomplete or corrupt; send it again", http.StatusUnprocessableEntity)
		return
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		// A file where a parent folder should be is a conflict the client resolves, not a 500.
		conflict(w, nil)
		return
	}
	if err := os.Chmod(part, 0o644); err != nil {
		jsonErr(w, "write error", http.StatusInternalServerError)
		return
	}
	if err := os.Rename(part, abs); err != nil {
		jsonErr(w, "write error", http.StatusInternalServerError)
		return
	}
	s.dropPartLock(part)
	if body.MTime > 0 {
		t := time.Unix(0, body.MTime)
		os.Chtimes(abs, t, t)
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		jsonErr(w, "write error", http.StatusInternalServerError)
		return
	}
	s.rememberHash(rel, hashRec{Size: fi.Size(), MTime: fi.ModTime().UnixNano(), Ino: syncproto.Ino(fi), Hash: body.Hash})
	s.thumbs.invalidateFolder(filepath.Dir(abs))
	writeJSON(w, http.StatusOK, syncproto.Entry{Path: rel, Size: fi.Size(), MTime: fi.ModTime().UnixNano(), Hash: body.Hash})
}

func (s *server) treeMatches(rel, abs string, expect map[string]string) (bool, error) {
	n := 0
	mismatch := errors.New("mismatch")
	err := filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == abs {
			return nil
		}
		if syncproto.IgnoredName(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		sub := rel + "/" + filepath.ToSlash(strings.TrimPrefix(p, abs+string(filepath.Separator)))
		want, ok := expect[sub]
		if !ok {
			return mismatch
		}
		n++
		if d.IsDir() {
			if want != syncproto.DirMarker {
				return mismatch
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil || !fi.Mode().IsRegular() {
			return mismatch
		}
		h, err := s.fileHash(sub, p, fi)
		if err != nil || h != want {
			return mismatch
		}
		return nil
	})
	if errors.Is(err, mismatch) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return n == len(expect), nil
}

// syncDeleteHandler — POST /api/sync/delete. A folder goes only if its contents are exactly expect.
func (s *server) syncDeleteHandler(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path   string            `json:"path"`
		Base   string            `json:"base"`
		Expect map[string]string `json:"expect"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, "bad request", http.StatusBadRequest)
		return
	}
	rel, abs, err := s.syncPath(body.Path)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}

	s.syncSt.opMu.Lock()
	defer s.syncSt.opMu.Unlock()

	cur, err := s.syncEntry(rel, abs)
	if err != nil {
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}
	if cur == nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	if cur.Dir {
		if body.Base != syncproto.DirMarker {
			conflict(w, cur)
			return
		}
		ok, err := s.treeMatches(rel, abs, body.Expect)
		if err != nil {
			jsonErr(w, "server error", http.StatusInternalServerError)
			return
		}
		if !ok {
			conflict(w, cur)
			return
		}
	} else if cur.Hash != body.Base {
		conflict(w, cur)
		return
	}
	if err := s.moveToTrash(abs); err != nil {
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}
	s.revokeSharesUnder(rel)
	s.thumbs.invalidateFolder(filepath.Dir(abs))
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// syncMoveHandler — POST /api/sync/move. Lets a local rename skip a re-upload.
func (s *server) syncMoveHandler(w http.ResponseWriter, r *http.Request) {
	var body struct {
		From string `json:"from"`
		To   string `json:"to"`
		Base string `json:"base"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, "bad request", http.StatusBadRequest)
		return
	}
	fromRel, fromAbs, err := s.syncPath(body.From)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	toRel, toAbs, err := s.syncPath(body.To)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}

	s.syncSt.opMu.Lock()
	defer s.syncSt.opMu.Unlock()

	cur, err := s.syncEntry(fromRel, fromAbs)
	if err != nil {
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}
	if cur == nil || cur.Dir || cur.Hash != body.Base {
		conflict(w, cur)
		return
	}
	if _, err := os.Lstat(toAbs); err == nil {
		conflict(w, nil)
		return
	}
	if err := os.MkdirAll(filepath.Dir(toAbs), 0o755); err != nil {
		conflict(w, nil)
		return
	}
	if err := os.Rename(fromAbs, toAbs); err != nil {
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}
	if fi, err := os.Lstat(toAbs); err == nil {
		s.rememberHash(toRel, hashRec{Size: fi.Size(), MTime: fi.ModTime().UnixNano(), Ino: syncproto.Ino(fi), Hash: cur.Hash})
	}
	s.retargetShares(fromRel, toRel)
	s.thumbs.invalidateFolder(filepath.Dir(fromAbs))
	s.thumbs.invalidateFolder(filepath.Dir(toAbs))
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// syncMkdirHandler — POST /api/sync/mkdir  body: {path}
func (s *server) syncMkdirHandler(w http.ResponseWriter, r *http.Request) {
	var body struct{ Path string }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, "bad request", http.StatusBadRequest)
		return
	}
	_, abs, err := s.syncPath(body.Path)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.syncSt.opMu.Lock()
	defer s.syncSt.opMu.Unlock()
	if err := os.MkdirAll(abs, 0o755); err != nil {
		conflict(w, nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// syncBinaryHandler — GET /api/sync/binary[?info=1]. Desktop clients update themselves from it.
func (s *server) syncBinaryHandler(w http.ResponseWriter, r *http.Request) {
	info, err := syncproto.Self()
	if err != nil {
		jsonErr(w, "can't read the server's binary", http.StatusInternalServerError)
		return
	}
	if r.URL.Query().Has("info") {
		writeJSON(w, http.StatusOK, info)
		return
	}
	f, err := os.Open(syncproto.SelfPath())
	if err != nil {
		jsonErr(w, "can't read the server's binary", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		jsonErr(w, "can't read the server's binary", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Sync-Binary-Hash", info.Hash)
	http.ServeContent(w, r, "", fi.ModTime(), f)
}
