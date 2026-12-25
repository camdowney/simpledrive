package handler

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The browser does all encryption and decryption; this side only ever handles age data.
const (
	backupKeyName     = "backup-vault.key.age" // the private key, under the passcode
	backupPubName     = "backup-vault.pub"     // the public key, plaintext
	openScriptName    = "open-vault.sh"
	legacyScriptName  = "recover.sh" // what open-vault.sh replaced in ordinary vaults
	windowsScriptName = "recover.ps1"
	// In the vault itself, so the setting survives a rename and shows on every device.
	noBrowserName = ".browser-unlock-off"
)

const ageSuffix = ".age"

// maxKeyFile is far above what age writes for one key; it only bounds the request.
const maxKeyFile = 16 << 10

var ageRecipient = regexp.MustCompile(`^age1[02-9ac-hj-np-z]{58}$`)

var (
	errPlainInVault = errors.New("this is a backup vault: files are encrypted in the browser before they are added")
	errVaultKeyFile = errors.New("this file belongs to the vault itself: without it the backups can't be opened")
	errVaultName    = errors.New("a backup has to keep its .age ending")
)

func isRegular(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsRegular()
}

// The key file alone marks one, so a stray copy of the public key doesn't turn a folder into it.
func isBackupVaultDir(abs string) bool { return isRegular(filepath.Join(abs, backupKeyName)) }

// backupRoot finds the backup vault dir is in, or "". Read from disk each time: sync edits it.
func (s *server) backupRoot(dir string) string {
	for s.underRoot(dir) {
		if isBackupVaultDir(dir) {
			return dir
		}
		if dir == s.cfg.RootDir {
			break
		}
		dir = filepath.Dir(dir)
	}
	return ""
}

func isVaultMachinery(name string) bool {
	return name == backupKeyName || name == backupPubName || name == openScriptName ||
		name == noBrowserName
}

func browserUnlockOff(root string) bool {
	_, err := os.Lstat(filepath.Join(root, noBrowserName))
	return err == nil
}

// isVaultKey reports whether abs is one of the two files a backup vault can't do without.
func isVaultKey(abs string) bool {
	name := filepath.Base(abs)
	return (name == backupKeyName || name == backupPubName) && isBackupVaultDir(filepath.Dir(abs))
}

// hiddenInBackupVault covers the vault's own files and anything a sync is still writing.
func (s *server) hiddenInBackupVault(abs string) bool {
	name, dir := filepath.Base(abs), filepath.Dir(abs)
	if isVaultMachinery(name) {
		return isBackupVaultDir(dir)
	}
	return strings.HasSuffix(name, ".tmp") && s.backupRoot(dir) != ""
}

func checkBackupName(name string) error {
	if isVaultMachinery(name) {
		return errVaultKeyFile
	}
	if !strings.HasSuffix(name, ageSuffix) || name == ageSuffix {
		return errPlainInVault
	}
	return nil
}

// sealedOnly passes src through once its first bytes prove it is age data.
func sealedOnly(name string, src io.Reader) (io.Reader, error) {
	if err := checkBackupName(name); err != nil {
		return nil, err
	}
	br := bufio.NewReader(src)
	if head, _ := br.Peek(len(ageHeader)); string(head) != ageHeader {
		return nil, errPlainInVault
	}
	return br, nil
}

// checkSealedTree refuses a file or folder holding anything that isn't already encrypted.
func checkSealedTree(abs string) error {
	return filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() {
			return errPlainInVault
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = sealedOnly(d.Name(), f)
		return err
	})
}

// checkVaultRelocate judges a move, copy or rename that touches a backup vault.
func (s *server) checkVaultRelocate(from, to string, removes bool) error {
	if removes && isVaultKey(from) {
		return errVaultKeyFile
	}
	root := s.backupRoot(filepath.Dir(to))
	if root == "" {
		return nil
	}
	if s.backupRoot(filepath.Dir(from)) != root {
		if err := checkSealedTree(from); err != nil {
			return err
		}
	}
	name := filepath.Base(to)
	if isVaultMachinery(name) {
		return errVaultKeyFile
	}
	if fi, err := os.Stat(from); err == nil && !fi.IsDir() &&
		strings.HasSuffix(from, ageSuffix) != strings.HasSuffix(name, ageSuffix) {
		return errVaultName
	}
	return nil
}

// checkAcrossVault does the same for a bucket: its objects can't be checked without fetching them.
func (s *server) checkAcrossVault(from, to *resolved, removes bool) error {
	if !to.isS3() && s.backupRoot(filepath.Dir(to.abs)) != "" {
		return errPlainInVault
	}
	if removes && !from.isS3() && isVaultKey(from.abs) {
		return errVaultKeyFile
	}
	return nil
}

func readPublicKey(root string) string {
	b, err := os.ReadFile(filepath.Join(root, backupPubName))
	if err != nil || len(b) > maxKeyFile {
		return ""
	}
	key := strings.TrimSpace(string(b))
	if !ageRecipient.MatchString(key) {
		return ""
	}
	return key
}

func (s *server) listBackupVault(w http.ResponseWriter, abs, root string, infos []os.DirEntry) {
	entries := make([]entry, 0, len(infos))
	for _, info := range infos {
		child := filepath.Join(abs, info.Name())
		if s.hiddenInBackupVault(child) {
			continue
		}
		fi, err := info.Info()
		if err != nil || !(fi.IsDir() || fi.Mode().IsRegular()) {
			continue
		}
		e := entry{Name: info.Name(), Modified: fi.ModTime().UTC(), IsDir: fi.IsDir()}
		if !e.IsDir {
			e.Size = fi.Size()
		}
		entries = append(entries, e)
	}
	sortEntriesForListing(entries)
	writeJSON(w, http.StatusOK, map[string]any{
		"path":        relOf(abs, s.cfg.RootDir),
		"backupVault": relOf(root, s.cfg.RootDir),
		"publicKey":   readPublicKey(root),
		"unlockOff":   browserUnlockOff(root),
		"entries":     entries,
	})
}

// vaultRequest decodes a small JSON body and resolves the local folder it names.
func (s *server) vaultRequest(w http.ResponseWriter, r *http.Request, body any, path *string) (string, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, 4*maxKeyFile)
	if err := json.NewDecoder(r.Body).Decode(body); err != nil {
		jsonErr(w, "bad request", http.StatusBadRequest)
		return "", false
	}
	return s.vaultFolder(w, r, *path)
}

func (s *server) vaultFolder(w http.ResponseWriter, r *http.Request, rel string) (string, bool) {
	res, ok := s.resolvePath(w, r, rel)
	if !ok {
		return "", false
	}
	if res.isS3() {
		jsonErr(w, "a vault can't live in a connected bucket", http.StatusBadRequest)
		return "", false
	}
	if fi, err := os.Stat(res.abs); err != nil || !fi.IsDir() {
		jsonErr(w, "folder not found", http.StatusNotFound)
		return "", false
	}
	return res.abs, true
}

// isPassphraseSealed keeps a bare key, or one anyone else could open, from being stored.
func isPassphraseSealed(b []byte) bool {
	return len(b) <= maxKeyFile && bytes.HasPrefix(b, []byte(ageHeader+"-> scrypt "))
}

// createNew writes a file only if the name is free, and leaves nothing behind when it fails.
func createNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}

// backupVaultCreateHandler — POST /api/vault/backup/create {path, publicKey, key}
func (s *server) backupVaultCreateHandler(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path      string `json:"path"`
		PublicKey string `json:"publicKey"`
		Key       []byte `json:"key"`
	}
	dir, ok := s.vaultRequest(w, r, &body, &body.Path)
	if !ok {
		return
	}
	if !ageRecipient.MatchString(body.PublicKey) || !isPassphraseSealed(body.Key) {
		jsonErr(w, "bad vault keys", http.StatusBadRequest)
		return
	}
	if dir == s.cfg.RootDir || s.inTrash(dir) {
		jsonErr(w, "pick a folder inside your Drive", http.StatusBadRequest)
		return
	}
	for _, name := range []string{backupKeyName, backupPubName} {
		// Lstat, and any error but absence: an unreadable or dangling key still counts as a key.
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			jsonErr(w, "this folder already has a backup vault key, so nothing was changed", http.StatusConflict)
			return
		}
	}
	if isVaultDir(dir) || s.backupRoot(dir) != "" {
		jsonErr(w, "a vault can't hold another vault", http.StatusConflict)
		return
	}
	if err := s.writeOpenScript(dir); err != nil {
		jsonErr(w, "write error", http.StatusInternalServerError)
		return
	}
	keyPath := filepath.Join(dir, backupKeyName)
	err := createNew(keyPath, body.Key)
	if err == nil {
		if err = createNew(filepath.Join(dir, backupPubName), []byte(body.PublicKey+"\n")); err != nil {
			os.Remove(keyPath)
		}
	}
	if os.IsExist(err) {
		jsonErr(w, "this folder already has a backup vault key, so nothing was changed", http.StatusConflict)
		return
	}
	if err != nil {
		jsonErr(w, "write error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// replaces is the key file the browser opened, so one that has since changed is never lost.
func (s *server) backupVaultPasscodeHandler(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path     string `json:"path"`
		Key      []byte `json:"key"`
		Replaces []byte `json:"replaces"`
	}
	dir, ok := s.vaultRequest(w, r, &body, &body.Path)
	if !ok {
		return
	}
	if !isBackupVaultDir(dir) {
		jsonErr(w, "this folder isn't a backup vault", http.StatusBadRequest)
		return
	}
	if !isPassphraseSealed(body.Key) {
		jsonErr(w, "bad vault key", http.StatusBadRequest)
		return
	}
	now, err := os.ReadFile(filepath.Join(dir, backupKeyName))
	if err != nil {
		jsonErr(w, "read error", http.StatusInternalServerError)
		return
	}
	if !bytes.Equal(now, body.Replaces) {
		jsonErr(w, "the vault's key file has changed since you unlocked it; lock it and try again", http.StatusConflict)
		return
	}
	if _, err := saveOverwrite(dir, backupKeyName, bytes.NewReader(body.Key)); err != nil {
		jsonErr(w, "write error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// browserUnlockHandler — POST /api/vault/browser-unlock {path, on}
func (s *server) browserUnlockHandler(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
		On   bool   `json:"on"`
	}
	dir, ok := s.vaultRequest(w, r, &body, &body.Path)
	if !ok {
		return
	}
	if !isBackupVaultDir(dir) && !isVaultDir(dir) {
		jsonErr(w, "this folder isn't a vault", http.StatusBadRequest)
		return
	}
	var err error
	if marker := filepath.Join(dir, noBrowserName); body.On {
		err = os.Remove(marker)
	} else {
		err = createNew(marker, []byte("SimpleDrive won't unlock this vault in the browser while this file is here.\n"))
	}
	if err != nil && browserUnlockOff(dir) == body.On {
		jsonErr(w, "write error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) openScript() ([]byte, error) {
	return fs.ReadFile(s.webFS, "web/static/vault/"+openScriptName)
}

func (s *server) writeOpenScript(dir string) error {
	want, err := s.openScript()
	if err != nil {
		return err
	}
	if _, err := saveOverwrite(dir, openScriptName, bytes.NewReader(want)); err != nil {
		return err
	}
	have, err := os.ReadFile(filepath.Join(dir, openScriptName))
	if err == nil && !bytes.Equal(have, want) {
		err = errors.New("the script did not save correctly")
	}
	return err
}

// The old script goes to the trash only once the new one is safely written.
func (s *server) vaultScriptHandler(w http.ResponseWriter, r *http.Request) {
	var dir string
	var ok bool
	if r.Method == http.MethodPost {
		var body struct {
			Path string `json:"path"`
		}
		dir, ok = s.vaultRequest(w, r, &body, &body.Path)
	} else {
		dir, ok = s.vaultFolder(w, r, r.URL.Query().Get("path"))
	}
	if !ok {
		return
	}
	backup := isBackupVaultDir(dir)
	if !backup && !isVaultDir(dir) {
		jsonErr(w, "this folder isn't a vault", http.StatusBadRequest)
		return
	}
	legacy := filepath.Join(dir, legacyScriptName)
	if r.Method == http.MethodPost {
		if err := s.writeOpenScript(dir); err != nil {
			jsonErr(w, "write error", http.StatusInternalServerError)
			return
		}
		if !backup && isRegular(legacy) {
			if err := s.moveToTrash(legacy); err != nil {
				jsonErr(w, "open-vault.sh was added, but recover.sh could not be removed", http.StatusInternalServerError)
				return
			}
		}
	}
	state := "missing"
	if have, err := os.ReadFile(filepath.Join(dir, openScriptName)); err == nil {
		state = "old"
		if want, err := s.openScript(); err == nil && bytes.Equal(have, want) {
			state = "current"
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"state":  state,
		"legacy": !backup && isRegular(legacy),
	})
}
