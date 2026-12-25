package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

const (
	testPub    = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kudu8jmcqwsgtg6"
	testScript = "#!/bin/bash\n# current\n"
)

var (
	testKey    = []byte(ageHeader + "-> scrypt c2FsdA 18\nfake\n--- mac\n")
	testSealed = []byte(ageHeader + "-> X25519 abc\nfake\n--- mac\ndata")
)

func backupServer(t *testing.T) (*server, string) {
	t.Helper()
	s, root := trashServer(t)
	s.webFS = fstest.MapFS{"web/static/vault/" + openScriptName: {Data: []byte(testScript)}}
	return s, root
}

func makeBackupVault(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	put(t, filepath.Join(dir, backupKeyName), testKey)
	put(t, filepath.Join(dir, backupPubName), []byte(testPub+"\n"))
	put(t, filepath.Join(dir, openScriptName), []byte(testScript))
	return dir
}

func put(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func jsonBody(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func createBody(t *testing.T, path string) string {
	return jsonBody(t, map[string]any{"path": path, "publicKey": testPub, "key": testKey})
}

func TestBackupVaultCreate(t *testing.T) {
	s, root := backupServer(t)
	os.Mkdir(filepath.Join(root, "B"), 0o755)
	if rec := postJSON(t, s.backupVaultCreateHandler, "/", createBody(t, "/B")); rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	for name, want := range map[string]string{
		backupKeyName: string(testKey), backupPubName: testPub + "\n", openScriptName: testScript,
	} {
		if got, err := os.ReadFile(filepath.Join(root, "B", name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}
	os.Mkdir(filepath.Join(root, "B", "sub"), 0o755)
	if rec := postJSON(t, s.backupVaultCreateHandler, "/", createBody(t, "/B/sub")); rec.Code != http.StatusConflict {
		t.Errorf("vault inside a vault: %d", rec.Code)
	}
}

func TestBackupVaultCreateNeverTouchesExistingKeys(t *testing.T) {
	for _, present := range []string{backupKeyName, backupPubName} {
		s, root := backupServer(t)
		put(t, filepath.Join(root, "B", present), []byte("mine"))
		if rec := postJSON(t, s.backupVaultCreateHandler, "/", createBody(t, "/B")); rec.Code != http.StatusConflict {
			t.Errorf("with %s present: got %d, want 409", present, rec.Code)
		}
		left, _ := os.ReadDir(filepath.Join(root, "B"))
		got, _ := os.ReadFile(filepath.Join(root, "B", present))
		if len(left) != 1 || string(got) != "mine" {
			t.Errorf("with %s present: folder was changed: %v %q", present, left, got)
		}
	}
	// A dangling link is a key that merely isn't readable right now.
	s, root := backupServer(t)
	os.Mkdir(filepath.Join(root, "B"), 0o755)
	os.Symlink("/nowhere", filepath.Join(root, "B", backupKeyName))
	if rec := postJSON(t, s.backupVaultCreateHandler, "/", createBody(t, "/B")); rec.Code != http.StatusConflict {
		t.Errorf("dangling key link: %d", rec.Code)
	}
}

func TestBackupVaultCreateRejectsUnsealedKey(t *testing.T) {
	s, root := backupServer(t)
	os.Mkdir(filepath.Join(root, "B"), 0o755)
	for _, key := range [][]byte{[]byte("AGE-SECRET-KEY-1ABC"), testSealed, nil} {
		body := jsonBody(t, map[string]any{"path": "/B", "publicKey": testPub, "key": key})
		if rec := postJSON(t, s.backupVaultCreateHandler, "/", body); rec.Code != http.StatusBadRequest {
			t.Errorf("key %q: %d", key, rec.Code)
		}
	}
	if left, _ := os.ReadDir(filepath.Join(root, "B")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

type listing struct {
	BackupVault string `json:"backupVault"`
	PublicKey   string `json:"publicKey"`
	Entries     []struct {
		Name          string `json:"name"`
		Size          int64  `json:"size"`
		IsVault       bool   `json:"isVault"`
		IsBackupVault bool   `json:"isBackupVault"`
	} `json:"entries"`
}

func listDir(t *testing.T, s *server, path string) (listing, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.filesHandler(rec, httptest.NewRequest(http.MethodGet, "/api/files?path="+url.QueryEscape(path), nil))
	var out listing
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err, rec.Body)
	}
	names := []string{}
	for _, e := range out.Entries {
		names = append(names, e.Name)
	}
	return out, strings.Join(names, "|")
}

// The sync edits the folder behind the server's back, so each listing has to be the disk as it is.
func TestBackupVaultListsDiskAsItIs(t *testing.T) {
	s, root := backupServer(t)
	dir := makeBackupVault(t, root, "B")
	put(t, filepath.Join(dir, "vpm", "a b.tar.gz.age"), testSealed)
	put(t, filepath.Join(dir, "vpm", "half.age.tmp"), testSealed)
	put(t, filepath.Join(dir, "vpm", backupPubName), []byte("not at the top, so not the vault's"))
	put(t, filepath.Join(dir, "vault.key.age"), testSealed)

	if out, _ := listDir(t, s, "/"); !out.Entries[0].IsBackupVault || out.Entries[0].IsVault {
		t.Error("parent listing doesn't mark the vault")
	}
	out, names := listDir(t, s, "/B")
	if names != "vpm|vault.key.age" || out.BackupVault != "/B" || out.PublicKey != testPub {
		t.Errorf("root listing: %q %+v", names, out)
	}
	out, names = listDir(t, s, "/B/vpm")
	if names != "a b.tar.gz.age|"+backupPubName || out.BackupVault != "/B" {
		t.Errorf("subfolder listing: %q %+v", names, out)
	}
	os.Rename(filepath.Join(dir, "vpm", "half.age.tmp"), filepath.Join(dir, "vpm", "half.age"))
	os.Remove(filepath.Join(dir, "vpm", "a b.tar.gz.age"))
	os.Remove(filepath.Join(dir, "vpm", backupPubName))
	if _, names = listDir(t, s, "/B/vpm"); names != "half.age" {
		t.Errorf("after outside changes: %q", names)
	}
	os.Remove(filepath.Join(dir, backupPubName))
	if out, _ = listDir(t, s, "/B"); out.PublicKey != "" || out.BackupVault != "/B" {
		t.Errorf("missing public key: %+v", out)
	}
}

func TestBackupVaultRefusesPlaintext(t *testing.T) {
	s, root := backupServer(t)
	dir := makeBackupVault(t, root, "B")
	put(t, filepath.Join(root, "plain.txt"), []byte("secret"))
	put(t, filepath.Join(root, "fake.age"), []byte("secret"))
	put(t, filepath.Join(root, "D", "in.age"), testSealed)
	put(t, filepath.Join(root, "D", "x.txt"), []byte("secret"))
	put(t, filepath.Join(root, "ok.age"), testSealed)
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)

	upload := func(name string, body []byte) int {
		rec := httptest.NewRecorder()
		s.uploadHandler(rec, uploadReq(t, "/api/files/upload?path=/B/sub", name, body))
		return rec.Code
	}
	chunk := func(name string, body []byte) int {
		rec := httptest.NewRecorder()
		target := "/c?path=/B/sub&id=0123456789abcdef" + name + "&offset=0&last=1&name=" + name
		s.uploadChunkHandler(rec, httptest.NewRequest(http.MethodPost, target, bytes.NewReader(body)))
		return rec.Code
	}
	for label, send := range map[string]func(string, []byte) int{"upload": upload, "chunk": chunk} {
		for name, body := range map[string][]byte{
			"a.txt": []byte("secret"), "a.age": []byte("secret"), "b.txt": testSealed, "empty.age": nil,
			backupKeyName: testKey, "c.age.tmp": testSealed,
		} {
			if code := send(name, body); code != http.StatusBadRequest {
				t.Errorf("%s of %s: got %d, want 400", label, name, code)
			}
		}
		if code := send(label+".txt.age", testSealed); code != http.StatusOK {
			t.Errorf("%s of a sealed file: %d", label, code)
		}
	}
	for path, want := range map[string]int{
		"/plain.txt": 400, "/fake.age": 400, "/D": 400, "/ok.age": 200,
	} {
		body := jsonBody(t, map[string]string{"from": path, "to": "/B/sub" + path})
		if rec := postJSON(t, s.copyHandler, "/", body); rec.Code != want {
			t.Errorf("copy %s in: %d, want %d", path, rec.Code, want)
		}
		if want == 400 {
			if rec := postJSON(t, s.moveHandler, "/", body); rec.Code != want {
				t.Errorf("move %s in: %d, want %d", path, rec.Code, want)
			}
		}
	}
	if rec := postJSON(t, s.writeHandler, "/w?path=/B/sub/n.txt", `{"content":"secret"}`); rec.Code != 400 {
		t.Errorf("text editor write: %d", rec.Code)
	}
	filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
		if b, _ := os.ReadFile(p); bytes.Contains(b, []byte("secret")) {
			t.Errorf("plaintext landed at %s", p)
		}
		return nil
	})
	if _, names := listDir(t, s, "/B/sub"); names != "chunk.txt.age|ok.age|upload.txt.age" {
		t.Errorf("sub holds %q", names)
	}
	// A clash keeps the real extension in front, so the opened copy is still a .txt.
	upload("upload.txt.age", testSealed)
	if _, err := os.Stat(filepath.Join(dir, "sub", "upload (1).txt.age")); err != nil {
		t.Error(err)
	}
}

func TestBackupVaultKeepsItsKeyFiles(t *testing.T) {
	s, root := backupServer(t)
	dir := makeBackupVault(t, root, "B")
	put(t, filepath.Join(dir, "a.age"), testSealed)
	for _, name := range []string{backupKeyName, backupPubName} {
		if rec := postJSON(t, s.deleteHandler, "/", jsonBody(t, map[string]string{"path": "/B/" + name})); rec.Code != 400 {
			t.Errorf("delete %s: %d", name, rec.Code)
		}
		if rec := postJSON(t, s.moveHandler, "/", jsonBody(t, map[string]string{"from": "/B/" + name, "to": "/" + name})); rec.Code != 400 {
			t.Errorf("move %s: %d", name, rec.Code)
		}
		if rec := postJSON(t, s.renameHandler, "/", jsonBody(t, map[string]string{"dir": "/B", "from": name, "to": "x.age"})); rec.Code != 400 {
			t.Errorf("rename %s: %d", name, rec.Code)
		}
	}
	for _, c := range []struct {
		to   string
		want int
	}{{"a.txt", 400}, {"a.age.tmp", 400}, {backupPubName, 400}, {noBrowserName, 400}, {"b.age", 200}} {
		if rec := postJSON(t, s.renameHandler, "/", jsonBody(t, map[string]string{"dir": "/B", "from": "a.age", "to": c.to})); rec.Code != c.want {
			t.Errorf("rename to %s: %d, want %d", c.to, rec.Code, c.want)
		}
	}
	if rec := postJSON(t, s.deleteHandler, "/", `{"path":"/B/b.age"}`); rec.Code != 200 {
		t.Errorf("delete a backup: %d", rec.Code)
	}
	if rec := postJSON(t, s.moveHandler, "/", `{"from":"/B","to":"/C"}`); rec.Code != 200 {
		t.Errorf("moving the whole vault: %d %s", rec.Code, rec.Body)
	}
}

func TestBackupVaultPasscodeReplacesOnlyTheKey(t *testing.T) {
	s, root := backupServer(t)
	dir := makeBackupVault(t, root, "B")
	put(t, filepath.Join(dir, "a.age"), testSealed)
	next := []byte(ageHeader + "-> scrypt bmV3 18\nnew\n--- mac\n")
	body := func(key []byte, replaces []byte) string {
		return jsonBody(t, map[string]any{"path": "/B", "key": key, "replaces": replaces})
	}
	if rec := postJSON(t, s.backupVaultPasscodeHandler, "/", body(next, []byte("stale"))); rec.Code != 409 {
		t.Errorf("stale: %d", rec.Code)
	}
	if rec := postJSON(t, s.backupVaultPasscodeHandler, "/", body([]byte("AGE-SECRET-KEY-1"), testKey)); rec.Code != 400 {
		t.Errorf("unsealed: %d", rec.Code)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, backupKeyName)); !bytes.Equal(got, testKey) {
		t.Fatal("a refused change altered the key")
	}
	if rec := postJSON(t, s.backupVaultPasscodeHandler, "/", body(next, testKey)); rec.Code != 200 {
		t.Fatalf("change: %d %s", rec.Code, rec.Body)
	}
	got, _ := os.ReadFile(filepath.Join(dir, backupKeyName))
	backup, _ := os.ReadFile(filepath.Join(dir, "a.age"))
	names, _ := os.ReadDir(dir)
	if !bytes.Equal(got, next) || !bytes.Equal(backup, testSealed) || len(names) != 4 {
		t.Errorf("after change: key %q, backup %q, %v", got, backup, names)
	}
}

func TestVaultScriptButton(t *testing.T) {
	s, root := backupServer(t)
	old := makeVault(t, root, "Old")
	put(t, filepath.Join(old, legacyScriptName), []byte("old way"))
	b := makeBackupVault(t, root, "B")
	put(t, filepath.Join(b, openScriptName), []byte("older copy"))
	put(t, filepath.Join(b, legacyScriptName), []byte("not ours to touch"))
	os.Mkdir(filepath.Join(root, "Plain"), 0o755)

	state := func(path string) string {
		rec := httptest.NewRecorder()
		s.vaultScriptHandler(rec, httptest.NewRequest(http.MethodGet, "/s?path="+path, nil))
		return strings.TrimSpace(rec.Body.String())
	}
	if got := state("/Old"); got != `{"legacy":true,"state":"missing"}` {
		t.Error(got)
	}
	if got := state("/B"); got != `{"legacy":false,"state":"old"}` {
		t.Error(got)
	}
	if rec := postJSON(t, s.vaultScriptHandler, "/", `{"path":"/Plain"}`); rec.Code != 400 {
		t.Errorf("ordinary folder: %d", rec.Code)
	}
	for _, p := range []string{"/Old", "/B"} {
		rec := postJSON(t, s.vaultScriptHandler, "/", jsonBody(t, map[string]string{"path": p}))
		if got := strings.TrimSpace(rec.Body.String()); got != `{"legacy":false,"state":"current"}` {
			t.Errorf("%s: %s", p, got)
		}
	}
	if isRegular(filepath.Join(old, legacyScriptName)) || !isRegular(filepath.Join(root, trashDirName, legacyScriptName)) {
		t.Error("recover.sh should be in the trash")
	}
	if !isRegular(filepath.Join(b, legacyScriptName)) {
		t.Error("a file in a backup vault was removed")
	}
}

// Without the new script safely in place the old one has to stay.
func TestVaultScriptKeepsOldOneWhenWriteFails(t *testing.T) {
	s, root := backupServer(t)
	s.webFS = fstest.MapFS{}
	old := makeVault(t, root, "Old")
	put(t, filepath.Join(old, legacyScriptName), []byte("old way"))
	if rec := postJSON(t, s.vaultScriptHandler, "/", `{"path":"/Old"}`); rec.Code != 500 {
		t.Errorf("got %d", rec.Code)
	}
	if !isRegular(filepath.Join(old, legacyScriptName)) {
		t.Error("recover.sh was removed")
	}
}

func TestSearchFindsBackupsNotMachinery(t *testing.T) {
	s, root := backupServer(t)
	dir := makeBackupVault(t, root, "B")
	put(t, filepath.Join(dir, "vpm", "vpm_2026.age"), testSealed)
	put(t, filepath.Join(dir, "vpm", "vpm_2027.age.tmp"), testSealed)
	rec := httptest.NewRecorder()
	s.searchHandler(rec, httptest.NewRequest(http.MethodGet, "/api/files/search?q=.age", nil))
	got := rec.Body.String()
	if !strings.Contains(got, "vpm_2026.age") || strings.Contains(got, "2027") || strings.Contains(got, backupKeyName) {
		t.Error(got)
	}
}

func TestVaultIndexKeepsPrevious(t *testing.T) {
	s, root := trashServer(t)
	dir := makeVault(t, root, "V")
	save := func(body string) int {
		rec := httptest.NewRecorder()
		s.uploadHandler(rec, uploadReq(t, "/u?path=/V&overwrite=1", vaultIndexName, []byte(body)))
		return rec.Code
	}
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		return string(b)
	}
	put(t, filepath.Join(dir, vaultIndexName), []byte(ageHeader+"one"))
	if save(ageHeader+"two") != 200 || read(vaultIndexName) != ageHeader+"two" || read(vaultPreviousName) != ageHeader+"one" {
		t.Errorf("first save: %q / %q", read(vaultIndexName), read(vaultPreviousName))
	}
	// Junk that replaced the index must not push the last good copy out as well.
	put(t, filepath.Join(dir, vaultIndexName), []byte("junk"))
	if save(ageHeader+"three") != 200 || read(vaultPreviousName) != ageHeader+"one" {
		t.Errorf("junk replaced the backup: %q", read(vaultPreviousName))
	}

	// A connection that drops mid-save.
	req := uploadReq(t, "/u?path=/V&overwrite=1", vaultIndexName, []byte(ageHeader+strings.Repeat("x", 5000)))
	cut := new(bytes.Buffer)
	cut.ReadFrom(req.Body)
	short := httptest.NewRequest(http.MethodPost, "/u?path=/V&overwrite=1", bytes.NewReader(cut.Bytes()[:2000]))
	short.Header = req.Header
	rec := httptest.NewRecorder()
	s.uploadHandler(rec, short)
	if rec.Code == 200 || read(vaultIndexName) != ageHeader+"three" {
		t.Errorf("cut-off save: %d, index %q", rec.Code, read(vaultIndexName))
	}
	names, _ := filepath.Glob(filepath.Join(dir, ".upload-*"))
	if len(names) != 0 {
		t.Errorf("left behind: %v", names)
	}
}

func TestBrowserUnlockToggle(t *testing.T) {
	s, root := backupServer(t)
	makeVault(t, root, "Old")
	makeBackupVault(t, root, "B")
	set := func(path string, on bool) int {
		return postJSON(t, s.browserUnlockHandler, "/", jsonBody(t, map[string]any{"path": path, "on": on})).Code
	}
	for _, p := range []string{"/Old", "/B"} {
		// Each step is asked for twice: a second click, or a second tab, must not fail.
		for _, on := range []bool{true, false, false, true, true} {
			if code := set(p, on); code != 200 {
				t.Errorf("%s on=%v: %d", p, on, code)
			}
			rec := httptest.NewRecorder()
			s.filesHandler(rec, httptest.NewRequest(http.MethodGet, "/api/files?path="+p, nil))
			body := rec.Body.String()
			if off := strings.Contains(body, `"unlockOff":true`); off == on || strings.Contains(body, noBrowserName) {
				t.Errorf("%s on=%v: %s", p, on, body)
			}
		}
	}
	if err := os.Mkdir(filepath.Join(root, "Plain"), 0o755); err != nil {
		t.Fatal(err)
	}
	if set("/Plain", false) != 400 || browserUnlockOff(filepath.Join(root, "Plain")) {
		t.Error("an ordinary folder took the setting")
	}
}
