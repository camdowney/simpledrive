package syncclient

import (
	"context"
	"crypto/sha256"
	"embed"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"simpledrive/internal/config"
	"simpledrive/internal/handler"
)

type rig struct {
	t      *testing.T
	root   string // the server's drive
	server string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	settleTime = 0
	dir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "xdgdata"))
	root := filepath.Join(dir, "drive")
	os.MkdirAll(root, 0o755)
	hash, _ := bcrypt.GenerateFromPassword([]byte("correct horse battery"), bcrypt.MinCost)
	cfg := &config.Config{
		Addr: ":0", RootDir: root, Username: "me", PasswordHash: string(hash), SessionHours: 1,
		ThumbCacheDir:  filepath.Join(dir, "thumbs"),
		PrefsPath:      filepath.Join(dir, "prefs.json"),
		TagsPath:       filepath.Join(dir, "tags.json"),
		MountsPath:     filepath.Join(dir, "mounts.json"),
		SharesPath:     filepath.Join(dir, "shares.json"),
		TrashIndexPath: filepath.Join(dir, "trash.json"),
		DevicesPath:    filepath.Join(dir, "devices.json"),
		SyncHashPath:   filepath.Join(dir, "synchash.json"),
	}
	ts := httptest.NewServer(handler.New(cfg, embed.FS{}))
	t.Cleanup(ts.Close)
	return &rig{t: t, root: root, server: ts.URL}
}

// device logs a new sync client in, with its own folder and state.
func (r *rig) device(name string) *syncer {
	r.t.Helper()
	token, err := newAPI(r.server, "").login(context.Background(), "me", "correct horse battery", "", name)
	if err != nil {
		r.t.Fatal(err)
	}
	dir := filepath.Join(r.t.TempDir(), name)
	os.MkdirAll(dir, 0o755)
	cfg := &Config{Server: r.server, Device: name, Token: token, Dir: dir}
	s, err := newSyncer(cfg, filepath.Join(r.t.TempDir(), "state.json"))
	if err != nil {
		r.t.Fatal(err)
	}
	return s
}

func (r *rig) sync(s *syncer) {
	r.t.Helper()
	if err := s.settle(context.Background()); err != nil {
		r.t.Fatalf("%s: %v", s.cfg.Device, err)
	}
}

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

func exists(root, rel string) bool {
	_, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
	return err == nil
}

// tree lists every file under root as path=content, skipping the server's bookkeeping.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		rel := filepath.ToSlash(strings.TrimPrefix(p, root+"/"))
		if fi.IsDir() && (rel == ".trash" || rel == ".uploads") {
			return filepath.SkipDir
		}
		if rel == markerName {
			return nil
		}
		if !fi.IsDir() {
			b, _ := os.ReadFile(p)
			out[rel] = string(b)
			if len(b) > 64 {
				out[rel] = fmt.Sprintf("%x", sha256.Sum256(b))
			}
		} else if p != root {
			out[rel+"/"] = ""
		}
		return nil
	})
	return out
}

func sameTrees(t *testing.T, a, b map[string]string) {
	t.Helper()
	if len(a) != len(b) {
		t.Fatalf("trees differ:\n%v\n%v", a, b)
	}
	for k, v := range a {
		if b[k] != v {
			t.Fatalf("trees differ at %s:\n%v\n%v", k, a, b)
		}
	}
}

func TestSyncBothWays(t *testing.T) {
	r := newRig(t)
	write(t, r.root, "docs/a.txt", "server a")
	write(t, r.root, "photo.jpg", "jpeg")
	os.MkdirAll(filepath.Join(r.root, "empty"), 0o755)

	a := r.device("laptop")
	r.sync(a)
	sameTrees(t, tree(t, r.root), tree(t, a.root))

	write(t, a.root, "docs/a.txt", "edited on laptop")
	write(t, a.root, "new/b.txt", "new on laptop")
	r.sync(a)
	if got := read(t, r.root, "docs/a.txt"); got != "edited on laptop" {
		t.Fatalf("server has %q", got)
	}
	sameTrees(t, tree(t, r.root), tree(t, a.root))

	b := r.device("desktop")
	r.sync(b)
	sameTrees(t, tree(t, r.root), tree(t, b.root))

	// A server-side edit, as the web editor would make, flows down.
	write(t, r.root, "photo.jpg", "edited on the web")
	r.sync(b)
	if got := read(t, b.root, "photo.jpg"); got != "edited on the web" {
		t.Fatalf("desktop has %q", got)
	}
}

func TestSyncConflictKeepsBoth(t *testing.T) {
	r := newRig(t)
	write(t, r.root, "notes.md", "v1")
	a, b := r.device("laptop"), r.device("desktop")
	r.sync(a)
	r.sync(b)

	write(t, a.root, "notes.md", "laptop version")
	write(t, b.root, "notes.md", "desktop version")
	r.sync(a)
	r.sync(b)
	r.sync(a)

	if got := read(t, r.root, "notes.md"); got != "laptop version" {
		t.Fatalf("first to sync should keep the name, server has %q", got)
	}
	var copies []string
	for p, body := range tree(t, r.root) {
		if strings.Contains(p, "(conflict ") {
			copies = append(copies, p)
			if body != "desktop version" || !strings.Contains(p, "desktop") {
				t.Fatalf("conflict copy %s holds %q", p, body)
			}
		}
	}
	if len(copies) != 1 {
		t.Fatalf("want one conflict copy, got %v", copies)
	}
	sameTrees(t, tree(t, r.root), tree(t, a.root))
	sameTrees(t, tree(t, r.root), tree(t, b.root))
}

func TestSyncFirstRunMatchesExistingCopy(t *testing.T) {
	r := newRig(t)
	write(t, r.root, "same.txt", "identical")
	write(t, r.root, "differs.txt", "server")
	a := r.device("laptop")
	write(t, a.root, "same.txt", "identical")
	write(t, a.root, "differs.txt", "local")
	r.sync(a)

	if got := read(t, a.root, "same.txt"); got != "identical" {
		t.Fatal(got)
	}
	n := 0
	for p := range tree(t, r.root) {
		if strings.HasPrefix(p, "differs (conflict ") {
			n++
		}
	}
	if n != 1 || read(t, r.root, "differs.txt") != "server" {
		t.Fatalf("want the server's version kept and one conflict copy: %v", tree(t, r.root))
	}
}

func TestSyncDeletesGoToTrash(t *testing.T) {
	r := newRig(t)
	write(t, r.root, "album/1.jpg", "one")
	write(t, r.root, "album/sub/2.jpg", "two")
	write(t, r.root, "keep.txt", "keep")
	a, b := r.device("laptop"), r.device("desktop")
	r.sync(a)
	r.sync(b)

	os.RemoveAll(filepath.Join(a.root, "album"))
	r.sync(a)
	if exists(r.root, "album") {
		t.Fatal("album still on the server")
	}
	// Trashed whole, so the web UI's restore brings the folder back intact.
	if read(t, r.root, ".trash/album/sub/2.jpg") != "two" {
		t.Fatal("album not in the server trash whole")
	}

	r.sync(b)
	if exists(b.root, "album") {
		t.Fatal("album still on the desktop")
	}
	trashed := filepath.Join(os.Getenv("XDG_DATA_HOME"), "Trash", "files", "album", "sub", "2.jpg")
	if _, err := os.Stat(trashed); err != nil {
		t.Fatalf("album not in the desktop trash: %v", err)
	}
	if read(t, b.root, "keep.txt") != "keep" {
		t.Fatal("unrelated file lost")
	}
}

func TestSyncEditBeatsDelete(t *testing.T) {
	r := newRig(t)
	write(t, r.root, "draft.txt", "v1")
	a, b := r.device("laptop"), r.device("desktop")
	r.sync(a)
	r.sync(b)

	os.Remove(filepath.Join(a.root, "draft.txt"))
	write(t, b.root, "draft.txt", "v2")
	r.sync(b)
	r.sync(a)
	if got := read(t, a.root, "draft.txt"); got != "v2" {
		t.Fatalf("laptop has %q", got)
	}

	write(t, a.root, "draft.txt", "v3")
	os.Remove(filepath.Join(b.root, "draft.txt"))
	r.sync(a)
	r.sync(b)
	if got := read(t, b.root, "draft.txt"); got != "v3" {
		t.Fatalf("desktop has %q", got)
	}
}

func TestSyncRenameMovesInsteadOfCopying(t *testing.T) {
	r := newRig(t)
	write(t, r.root, "big.bin", strings.Repeat("x", 1<<20))
	a, b := r.device("laptop"), r.device("desktop")
	r.sync(a)
	r.sync(b)

	os.MkdirAll(filepath.Join(a.root, "archive"), 0o755)
	os.Rename(filepath.Join(a.root, "big.bin"), filepath.Join(a.root, "archive", "big.bin"))
	ops := planFor(t, a)
	if len(ops) != 2 || ops[0].kind != opRemoteMove {
		t.Fatalf("want a remote move and a mkdir, got %+v", ops)
	}
	r.sync(a)
	if exists(r.root, "big.bin") || !exists(r.root, "archive/big.bin") {
		t.Fatal("not moved on the server")
	}

	ops = planFor(t, b)
	hasMove := false
	for _, o := range ops {
		if o.kind == opDownload {
			t.Fatalf("desktop would download instead of move: %+v", ops)
		}
		hasMove = hasMove || o.kind == opLocalMove
	}
	if !hasMove {
		t.Fatalf("no local move: %+v", ops)
	}
	r.sync(b)
	sameTrees(t, tree(t, r.root), tree(t, b.root))
}

func planFor(t *testing.T, s *syncer) []op {
	t.Helper()
	ig := loadIgnore(s.root)
	ls, err := scanLocal(s.root, s.st.Local, ig)
	if err != nil {
		t.Fatal(err)
	}
	remote, _, err := s.api.manifest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ops, _ := plan(ls.entries, remote, s.st.Base, ls.held)
	orderOps(ops)
	return ops
}

func TestSyncRefusesWhenLocalFolderVanishes(t *testing.T) {
	r := newRig(t)
	write(t, r.root, "a.txt", "a")
	a := r.device("laptop")
	r.sync(a)

	// An unmounted disk leaves an empty mount point behind, marker and all gone.
	os.Remove(filepath.Join(a.root, "a.txt"))
	os.Remove(filepath.Join(a.root, markerName))
	if err := a.settle(context.Background()); err == nil {
		t.Fatal("a folder without its marker should stop the sync, not delete the server's copy")
	}
	if !exists(r.root, "a.txt") {
		t.Fatal("server file deleted")
	}

	os.RemoveAll(a.root)
	if err := a.settle(context.Background()); err == nil {
		t.Fatal("a missing folder should stop the sync")
	}
}

func TestSyncIgnoreFile(t *testing.T) {
	r := newRig(t)
	a := r.device("laptop")
	write(t, a.root, ".sdignore", "node_modules\n/build\n*.tmp\n")
	write(t, a.root, "src/node_modules/x.js", "x")
	write(t, a.root, "build/out.bin", "o")
	write(t, a.root, "src/build/keep.txt", "k")
	write(t, a.root, "scratch.tmp", "t")
	r.sync(a)
	for _, p := range []string{"src/node_modules", "build", "scratch.tmp"} {
		if exists(r.root, p) {
			t.Fatalf("%s should be ignored", p)
		}
	}
	if !exists(r.root, "src/build/keep.txt") || !exists(r.root, ".sdignore") {
		t.Fatal("a non-ignored file did not sync")
	}
}

// Both ends may still have Syncthing's folders from before the switch; neither side's may cross.
func TestSyncSkipsSyncthingFiles(t *testing.T) {
	r := newRig(t)
	write(t, r.root, ".stversions/old~1.txt", "server history")
	write(t, r.root, ".stfolder/.keep", "")
	a := r.device("laptop")
	write(t, a.root, ".stversions/mine~2.txt", "local history")
	write(t, a.root, "docs/.syncthing.a.txt.tmp", "partial")
	write(t, a.root, "docs/a.txt", "real")
	r.sync(a)
	if exists(r.root, ".stversions/mine~2.txt") || exists(r.root, "docs/.syncthing.a.txt.tmp") {
		t.Fatal("Syncthing's local files reached the server")
	}
	if exists(a.root, ".stversions/old~1.txt") || exists(a.root, ".stfolder/.keep") {
		t.Fatal("Syncthing's server files reached this computer")
	}
	if read(t, r.root, "docs/a.txt") != "real" {
		t.Fatal("an ordinary file did not sync")
	}
}

func TestServerRefusesStaleWrite(t *testing.T) {
	r := newRig(t)
	write(t, r.root, "f.txt", "v1")
	a := r.device("laptop")
	r.sync(a)

	write(t, r.root, "f.txt", "changed on the server")
	ctx := context.Background()
	if err := a.api.remove(ctx, "f.txt", a.st.Base["f.txt"].Hash, nil); err != errConflict {
		t.Fatalf("delete over a stale base: got %v, want a conflict", err)
	}
	if err := a.api.move(ctx, "f.txt", "g.txt", a.st.Base["f.txt"].Hash); err != errConflict {
		t.Fatalf("move over a stale base: got %v, want a conflict", err)
	}
	if read(t, r.root, "f.txt") != "changed on the server" {
		t.Fatal("server copy clobbered")
	}
	if err := a.api.mkdir(ctx, ".trash/x"); err == nil {
		t.Fatal("a path in the server's trash accepted")
	}
	if !exists(a.root, markerName) || exists(r.root, markerName) {
		t.Fatal("the folder marker must exist locally and never sync")
	}
	if _, err := newAPI(r.server, "wrong").uploadOffset(ctx, strings.Repeat("a", 32)); err == nil {
		t.Fatal("bad token accepted")
	}
}
