package handler

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"simpledrive/internal/auth"

	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/bcrypt"
)

func loginServer(t *testing.T) *server {
	t.Helper()
	s, _ := backupServer(t)
	dir := t.TempDir()
	hash, _ := bcrypt.GenerateFromPassword([]byte("pw"), bcrypt.MinCost)
	s.cfg.Username, s.cfg.PasswordHash = "me", string(hash)
	s.cfg.TwoFactorPath = filepath.Join(dir, "twofactor.json")
	s.cfg.DevicesPath = filepath.Join(dir, "devices.json")
	s.cfg.Path = filepath.Join(dir, "config.json")
	os.WriteFile(s.cfg.Path, nil, 0600)
	s.sessions, s.limiter = auth.NewStore(time.Hour), auth.NewRateLimiter()
	return s
}

func tryLogin(s *server, h http.HandlerFunc, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/", strings.NewReader(body))
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func web(code, extra string) string {
	return `{"username":"me","password":"pw","code":"` + code + `"` + extra + `}`
}

func turnOn(t *testing.T, s *server) (secret string, backup []string) {
	t.Helper()
	secret, _, err := NewTwoFactorKey(s.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := EnableTwoFactor(s.cfg, secret, "12"); ok || TwoFactorOn(s.cfg) {
		t.Fatal("turned on by a wrong code")
	}
	// The step before now, so the current code is still unspent.
	code, _ := totp.GenerateCode(secret, time.Now().Add(-30*time.Second))
	backup, ok, err := EnableTwoFactor(s.cfg, secret, code)
	if !ok || err != nil || len(backup) != backupCodes {
		t.Fatalf("turning on: %v %v %d", ok, err, len(backup))
	}
	return secret, backup
}

func TestTwoFactorLogin(t *testing.T) {
	s := loginServer(t)
	if w := tryLogin(s, s.loginHandler, web("", "")); w.Code != 200 {
		t.Fatalf("off, yet: %d", w.Code)
	}
	secret, backup := turnOn(t, s)
	code, _ := totp.GenerateCode(secret, time.Now())

	w := tryLogin(s, s.loginHandler, web("", ""))
	if w.Code != 401 || !strings.Contains(w.Body.String(), `"needCode":true`) || len(w.Result().Cookies()) > 0 {
		t.Fatalf("no code: %d %s", w.Code, w.Body)
	}
	if w := tryLogin(s, s.loginHandler, `{"username":"me","password":"no","code":"`+code+`"}`); w.Code != 401 || strings.Contains(w.Body.String(), "needCode") {
		t.Fatalf("wrong password: %d %s", w.Code, w.Body)
	}
	w = tryLogin(s, s.loginHandler, web(code, `,"remember":true`))
	if w.Code != 200 {
		t.Fatalf("right code: %d %s", w.Code, w.Body)
	}
	var trust *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == trustCookie {
			trust = c
		}
	}
	if w := tryLogin(s, s.loginHandler, web(code, "")); w.Code != 401 {
		t.Fatalf("a used code worked again: %d", w.Code)
	}
	if trust == nil || tryLogin(s, s.loginHandler, web("", ""), trust).Code != 200 {
		t.Fatal("remembered browser was asked again")
	}
	if tryLogin(s, s.loginHandler, `{"username":"me","password":"no"}`, trust).Code != 401 {
		t.Fatal("remembered browser skipped the password")
	}

	sync := func(code string) int {
		return tryLogin(s, s.syncLoginHandler, web(code, `,"device":"d"`)).Code
	}
	if sync(backup[0]) != 200 || sync(backup[0]) != 401 || sync(strings.ReplaceAll(backup[1], "-", " ")) != 200 {
		t.Fatal("a backup code should work once")
	}

	hash, _ := bcrypt.GenerateFromPassword([]byte("pw"), bcrypt.MinCost)
	s.cfg.PasswordHash = string(hash)
	if tryLogin(s, s.loginHandler, web("", ""), trust).Code != 401 {
		t.Fatal("a password change left the browser remembered")
	}
	DisableTwoFactor(s.cfg)
	if tryLogin(s, s.loginHandler, web("", "")).Code != 200 {
		t.Fatal("still asked after turning it off")
	}
}

func TestTwoFactorGuessing(t *testing.T) {
	s := loginServer(t)
	_, backup := turnOn(t, s)
	codes := map[int]int{}
	for range 8 {
		// The right password between guesses must not clear the count.
		tryLogin(s, s.loginHandler, web("", ""))
		codes[tryLogin(s, s.loginHandler, web("000", "")).Code]++
	}
	if codes[401] != 5 || codes[429] != 3 {
		t.Fatalf("one address: %v", codes)
	}
	for range maxCodeFails {
		s.limiter = auth.NewRateLimiter() // a fresh address each time
		tryLogin(s, s.loginHandler, web("000", ""))
	}
	s.limiter = auth.NewRateLimiter()
	if c := tryLogin(s, s.loginHandler, web(backup[0], "")).Code; c != 429 {
		t.Fatalf("many addresses: %d, want 429", c)
	}
}

func TestTwoFactorFileDamagedRefusesLogin(t *testing.T) {
	s := loginServer(t)
	for _, data := range []string{"", "{", "{}"} {
		os.WriteFile(s.cfg.TwoFactorPath, []byte(data), 0600)
		if c := tryLogin(s, s.loginHandler, web("", "")).Code; c != 500 {
			t.Errorf("%q: %d, want 500", data, c)
		}
	}
}

func TestPasswordChangeSignsOutDevices(t *testing.T) {
	s := loginServer(t)
	tryLogin(s, s.syncLoginHandler, web("", `,"device":"new"`))
	devs, _ := s.devicesCache.load(s.cfg.DevicesPath)
	devs = append(devs, device{Name: "from-before", TokenHash: tokenHash("t")})
	writeDevices(s.cfg.DevicesPath, devs)
	left := func() int { d, _ := ListDevices(s.cfg); return len(d) }
	known := func() bool {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", "Bearer t")
		return s.deviceFor(r) != nil
	}

	s.dropOldLogins()
	if left() != 2 || !known() {
		t.Fatal("a restart alone signed a device out")
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte("pw2"), bcrypt.MinCost)
	s.cfg.PasswordHash = string(hash)
	if known() {
		t.Fatal("an old login outlived the password")
	}
	if s.dropOldLogins(); left() != 0 {
		t.Fatal("old devices still listed")
	}
}

func TestShareExpires(t *testing.T) {
	s, _ := sharedServer(t, shareView)
	_, sh := doJSON(t, s.sharesHandler, "POST", "/api/shares", map[string]any{"path": "/Public", "mode": shareView, "days": 7})
	tok := sh["token"].(string)
	if got, _ := s.lookupShare(tok); got == nil {
		t.Fatal("a new link doesn't work")
	}
	if w, _ := doJSON(t, s.sharesHandler, "POST", "/api/shares", map[string]any{"path": "/Public", "mode": shareView, "days": -1}); w.Code != 400 {
		t.Fatalf("negative days: %d", w.Code)
	}
	shares, _ := s.readShares()
	past := time.Now().Add(-time.Second)
	shares[1].Expires = &past
	s.writeShares(shares)
	if w, _ := doJSONWithCookie(t, s.requireAccess(s.filesHandler, accessRead), "GET", "/api/files?path=/Public", nil, tok); w.Code != 401 {
		t.Fatalf("expired link: %d", w.Code)
	}
	w := httptest.NewRecorder()
	s.shareEntryHandler(w, httptest.NewRequest("GET", "/s/"+tok, nil))
	if w.Code != 404 {
		t.Fatalf("opening an expired link: %d", w.Code)
	}
}

func TestHTTPSOnlyHeader(t *testing.T) {
	s := &server{}
	h := s.securityHeaders(http.NotFoundHandler())
	for _, https := range []bool{true, false} {
		r := httptest.NewRequest("GET", "/", nil)
		if https {
			r.Header.Set("X-Forwarded-Proto", "https")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if got := w.Header().Get("Strict-Transport-Security") != ""; got != https {
			t.Errorf("https=%v: sent=%v", https, got)
		}
	}
}

func TestTwoFactorSetupFromThePage(t *testing.T) {
	s := loginServer(t)
	send := func(h http.HandlerFunc, password, secret, code string) (int, string) {
		w := tryLogin(s, h, `{"password":"`+password+`","secret":"`+secret+`","code":"`+code+`"}`)
		return w.Code, w.Body.String()
	}
	if c, body := send(s.twoFactorStartHandler, "no", "", ""); c != 403 || strings.Contains(body, "secret") {
		t.Fatalf("wrong password: %d %s", c, body)
	}
	secret, _, _ := NewTwoFactorKey(s.cfg)
	code, _ := totp.GenerateCode(secret, time.Now())
	empty, _ := totp.GenerateCode("", time.Now())
	for _, c := range []struct {
		password, secret, code string
		want                   int
	}{{"no", secret, code, 403}, {"pw", secret, "000", 400}, {"pw", "", empty, 400}} {
		if got, _ := send(s.twoFactorEnableHandler, c.password, c.secret, c.code); got != c.want || TwoFactorOn(s.cfg) {
			t.Fatalf("%+v: %d", c, got)
		}
	}
	if c, body := send(s.twoFactorEnableHandler, "pw", secret, code); c != 200 || !strings.Contains(body, "codes") {
		t.Fatalf("enable: %d %s", c, body)
	}
	before, _ := os.ReadFile(s.cfg.TwoFactorPath)
	other, _, _ := NewTwoFactorKey(s.cfg)
	code, _ = totp.GenerateCode(other, time.Now())
	if c, _ := send(s.twoFactorEnableHandler, "pw", other, code); c != 409 {
		t.Fatalf("set up over an existing one: %d", c)
	}
	if after, _ := os.ReadFile(s.cfg.TwoFactorPath); string(after) != string(before) {
		t.Fatal("the existing setup changed")
	}
	for range 6 {
		send(s.twoFactorStartHandler, "no", "", "")
	}
	if c, _ := send(s.twoFactorStartHandler, "pw", "", ""); c != 429 {
		t.Fatalf("password guesses aren't limited: %d", c)
	}
}
