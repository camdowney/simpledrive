package handler

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"simpledrive/internal/auth"
)

func TestBackgroundPanicIsContained(t *testing.T) {
	c := newThumbCache(t.TempDir())
	c.background(func() { panic("bad image") })
	// A full semaphore means the slot was never given back.
	for i := 0; i < cap(c.bgSem); i++ {
		select {
		case c.bgSem <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatal("the slot was not released")
		}
	}
}

func TestLoginBodyIsCapped(t *testing.T) {
	s, _ := backupServer(t)
	s.limiter = auth.NewRateLimiter()
	for _, h := range []http.HandlerFunc{s.loginHandler, s.syncLoginHandler} {
		rec := postJSON(t, h, "/", `{"username":"`+strings.Repeat("a", maxLoginBody)+`","device":"d"}`)
		if rec.Code != 400 {
			t.Errorf("oversized login: %d, want 400", rec.Code)
		}
	}
}

func TestOtherSitesCantWrite(t *testing.T) {
	h := refuseOtherSites(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	for _, c := range []struct {
		method, site string
		want         int
	}{
		{"POST", "cross-site", 403}, {"DELETE", "same-site", 403},
		{"POST", "same-origin", 200}, {"POST", "none", 200}, {"POST", "", 200}, {"GET", "cross-site", 200},
	} {
		r := httptest.NewRequest(c.method, "/", nil)
		r.Header.Set("Sec-Fetch-Site", c.site)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s from %q: %d, want %d", c.method, c.site, w.Code, c.want)
		}
	}
}

func TestLinksCantPlantVaultFiles(t *testing.T) {
	for _, mode := range []string{shareDrop, shareEdit} {
		s, sh := sharedServer(t, mode)
		s.webFS = fstest.MapFS{"web/static/vault/" + openScriptName: {Data: []byte(testScript)}}
		dir := filepath.Join(s.cfg.RootDir, "Public")
		upload := func(name, body, extra string) int {
			r := uploadReq(t, "/u?path=/Public"+extra, name, []byte(body))
			r.AddCookie(&http.Cookie{Name: shareCookie, Value: sh.Token})
			w := httptest.NewRecorder()
			s.requireAccess(s.uploadHandler, accessUpload)(w, r)
			return w.Code
		}
		for _, name := range []string{backupKeyName, backupPubName, noBrowserName, openScriptName, legacyScriptName, windowsScriptName} {
			if code := upload(name, "evil", ""); code != 403 {
				t.Errorf("%s link, upload %s: %d", mode, name, code)
			}
			if w := asShare(t, s, sh, s.uploadChunkHandler, accessUpload, "POST",
				"/c?path=/Public&id=0123456789abcdef&offset=0&last=1&name="+name, "evil"); w.Code != 403 {
				t.Errorf("%s link, chunked %s: %d", mode, name, w.Code)
			}
			if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
				t.Errorf("%s link left %s behind", mode, name)
			}
		}
		if code := upload("photo.txt", "fine", ""); code != 200 {
			t.Errorf("%s link, ordinary upload: %d", mode, code)
		}
		want := map[string]int{shareDrop: 403, shareEdit: 200}[mode]
		if code := upload(vaultKeyName, ageHeader, ""); code != want {
			t.Errorf("%s link, new vault: %d, want %d", mode, code, want)
		}
		if mode == shareDrop {
			continue
		}

		script := filepath.Join(dir, openScriptName)
		if code := upload(openScriptName, testScript, "&overwrite=1"); code != 200 {
			t.Errorf("our own script was refused: %d", code)
		}
		post := func(h http.HandlerFunc, body any) int {
			return asShare(t, s, sh, h, accessWrite, "POST", "/x?path=/Public/"+openScriptName, body).Code
		}
		codes := []int{
			upload(openScriptName, "evil", "&overwrite=1"),
			post(s.writeHandler, map[string]string{"content": "evil"}),
			post(s.renameHandler, map[string]string{"dir": "/Public/Sub", "from": "deep.txt", "to": openScriptName}),
			post(s.moveHandler, map[string]string{"from": "/Public/note.txt", "to": "/Public/Sub/" + openScriptName}),
			post(s.copyHandler, map[string]string{"from": "/Public/note.txt", "to": "/Public/Sub/" + openScriptName}),
		}
		for i, code := range codes {
			if code != 403 {
				t.Errorf("way %d of swapping the script: %d", i, code)
			}
		}
		if got, _ := os.ReadFile(script); string(got) != testScript {
			t.Errorf("script now holds %q", got)
		}
		if code := post(s.renameHandler, map[string]string{"dir": "/Public", "from": "note.txt", "to": "renamed.txt"}); code != 200 {
			t.Errorf("ordinary rename: %d", code)
		}
		if code := post(s.mkdirHandler, map[string]any{"path": "/Public", "unique": true}); code != 409 {
			t.Errorf("folder beside the share: %d", code)
		}
		if code := post(s.mkdirHandler, map[string]any{"path": "/Public/Sub", "unique": true}); code != 200 {
			t.Errorf("folder inside the share: %d", code)
		}
	}
}

func TestFileLinkCantAddASibling(t *testing.T) {
	s, sh := sharedServer(t, shareEdit)
	sh.Path = "Public/a.jpg"
	put(t, filepath.Join(s.cfg.RootDir, sh.Path), []byte("x"))
	if err := s.writeShares([]share{*sh}); err != nil {
		t.Fatal(err)
	}
	w := asShare(t, s, sh, s.resizeImageHandler, accessWrite, "POST", "/", map[string]any{"path": "/Public/a.jpg", "maxDim": 800, "quality": 80})
	if w.Code != 403 {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
}
