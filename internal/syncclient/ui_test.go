package syncclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"simpledrive/internal/syncproto"
)

func uiRig(t *testing.T) (*rig, *uiServer, string) {
	t.Helper()
	r := newRig(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".data"))
	a := NewAgent(time.Minute)
	t.Cleanup(a.stop)
	return r, &uiServer{a: a, key: strings.Repeat("k", 64), addr: DefaultUIAddr, quit: func() {}}, home
}

func (u *uiServer) do(t *testing.T, method, path, body string, mut func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://"+DefaultUIAddr+path, strings.NewReader(body))
	req.Host = DefaultUIAddr
	req.AddCookie(&http.Cookie{Name: uiCookie, Value: u.key})
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if mut != nil {
		mut(req)
	}
	rec := httptest.NewRecorder()
	u.ServeHTTP(rec, req)
	return rec
}

func TestUIGates(t *testing.T) {
	_, u, _ := uiRig(t)
	cases := []struct {
		name string
		mut  func(*http.Request)
		want int
	}{
		{"ok", nil, 200},
		{"rebound host", func(r *http.Request) { r.Host = "evil.example:47321" }, 403},
		{"no cookie", func(r *http.Request) { r.Header.Del("Cookie") }, 401},
		{"wrong cookie", func(r *http.Request) {
			r.Header.Del("Cookie")
			r.AddCookie(&http.Cookie{Name: uiCookie, Value: "nope"})
		}, 401},
		{"form post", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, 400},
		{"foreign origin", func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, 403},
	}
	for _, c := range cases {
		if rec := u.do(t, http.MethodPost, "/api/sync-now", "{}", c.mut); rec.Code != c.want {
			t.Errorf("%s: got %d, want %d", c.name, rec.Code, c.want)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "http://"+DefaultUIAddr+"/?k="+u.key, nil)
	rec := httptest.NewRecorder()
	u.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Set-Cookie"), uiCookie+"="+u.key) {
		t.Fatalf("key link: got %d %v", rec.Code, rec.Header())
	}
}

func TestUISetupThroughThePage(t *testing.T) {
	r, u, home := uiRig(t)
	write(t, r.root, "hello.txt", "from the drive")

	var st Status
	first := u.do(t, http.MethodGet, "/api/status", "", nil).Body.Bytes()
	if !strings.Contains(string(first), `"events":[]`) {
		t.Fatalf("the page needs a list, even empty: %s", first)
	}
	json.Unmarshal(first, &st)
	if st.State != "setup" {
		t.Fatalf("want setup, got %q", st.State)
	}

	bad := `{"server":"` + r.server + `","username":"me","password":"wrong","device":"mint","dir":"~/Drive"}`
	if rec := u.do(t, http.MethodPost, "/api/setup", bad, nil); rec.Code != 400 || !strings.Contains(rec.Body.String(), "couldn't sign in") {
		t.Fatalf("bad password: %d %s", rec.Code, rec.Body)
	}
	good := `{"server":"` + r.server + `","username":"me","password":"correct horse battery","device":"mint","dir":"~/Drive","autostart":true}`
	if rec := u.do(t, http.MethodPost, "/api/setup", strings.Replace(good, "~/Drive", "~", 1), nil); rec.Code != 400 {
		t.Fatalf("home folder accepted: %d", rec.Code)
	}
	if rec := u.do(t, http.MethodPost, "/api/setup", good, nil); rec.Code != 200 {
		t.Fatalf("setup: %d %s", rec.Code, rec.Body)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		json.Unmarshal(u.do(t, http.MethodGet, "/api/status", "", nil).Body.Bytes(), &st)
		if st.State == "idle" || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if st.State != "idle" || read(t, filepath.Join(home, "Drive"), "hello.txt") != "from the drive" {
		t.Fatalf("not synced: %+v", st)
	}
	if len(st.Events) == 0 || st.Events[0].Op != "download" {
		t.Fatalf("activity: %+v", st.Events)
	}
	if !st.Autostart {
		t.Fatal("autostart not set")
	}
	entry, err := os.ReadFile(autostartPath())
	if err != nil || !strings.Contains(string(entry), "sync -no-browser") {
		t.Fatalf("autostart entry: %v %s", err, entry)
	}
	if _, err := os.Stat(menuPath()); err != nil {
		t.Fatal("no apps-menu entry")
	}

	if rec := u.do(t, http.MethodPost, "/api/pause", "{}", nil); rec.Code != 200 {
		t.Fatal(rec.Body)
	}
	json.Unmarshal(u.do(t, http.MethodGet, "/api/status", "", nil).Body.Bytes(), &st)
	if st.State != "paused" {
		t.Fatalf("want paused, got %q", st.State)
	}

	cfg, _ := LoadConfig()
	if rec := u.do(t, http.MethodPost, "/api/signout", "{}", nil); rec.Code != 200 {
		t.Fatal(rec.Body)
	}
	json.Unmarshal(u.do(t, http.MethodGet, "/api/status", "", nil).Body.Bytes(), &st)
	if st.State != "setup" || autostartEnabled() {
		t.Fatalf("after sign-out: %+v", st)
	}
	// Signing out revokes the token on the server too.
	if _, err := newAPI(r.server, cfg.Token).uploadOffset(context.Background(), strings.Repeat("a", 32)); err == nil {
		t.Fatal("token still valid after sign-out")
	}
}

func TestDesktopExecQuoting(t *testing.T) {
	got := execArg(`/home/me/My Apps/simple"drive$1%`)
	want := `"/home/me/My Apps/simple\\"drive\\$1%%"`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestEntriesFollowTheBinary(t *testing.T) {
	uiRig(t)
	os.MkdirAll(filepath.Dir(menuPath()), 0o755)
	os.WriteFile(menuPath(), []byte("Exec=\"/gone/Downloads/simpledrive\" sync\n"), 0o644)
	os.MkdirAll(filepath.Dir(autostartPath()), 0o755)
	os.WriteFile(autostartPath(), []byte("Exec=\"/gone/Downloads/simpledrive\" sync -no-browser\n"), 0o644)
	refreshEntries()
	exe, _ := os.Executable()
	for _, p := range []string{menuPath(), autostartPath()} {
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), "/gone/") || !strings.Contains(string(b), filepath.Base(exe)) {
			t.Fatalf("%s still points at the old copy: %s", p, b)
		}
	}
}

func TestInstallCopiesToLocalBin(t *testing.T) {
	uiRig(t)
	dst, err := Install()
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := installedPath(); dst != want {
		t.Fatalf("installed to %s, want %s", dst, want)
	}
	self, _ := syncproto.SelfHash()
	if got, _ := syncproto.HashFile(dst); got != self {
		t.Fatal("the installed copy isn't this binary")
	}
	if again, err := Install(); err != nil || again != dst {
		t.Fatalf("reinstall: %s %v", again, err)
	}
	if exe, _ := entryExe(); exe != dst {
		t.Fatalf("entries would run %s, not the installed copy", exe)
	}
}
