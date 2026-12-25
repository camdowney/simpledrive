package syncclient

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"simpledrive/internal/syncproto"
)

// DefaultUIAddr is fixed so a second launch finds the first instead of starting another.
const DefaultUIAddr = "127.0.0.1:47321"

const uiCookie = "sdsync_ui"

//go:embed ui
var uiFS embed.FS

// uiKey gates the page: anything else on this machine can reach the port, but not this 0600 file.
func uiKey() (string, error) {
	cp, err := ConfigPath()
	if err != nil {
		return "", err
	}
	p := filepath.Join(filepath.Dir(cp), "ui-key")
	if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		return strings.TrimSpace(string(b)), nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	key := hex.EncodeToString(b)
	return key, writeAtomic(p, []byte(key+"\n"), 0o600)
}

// Serve runs the sync with its web UI until the UI's Quit or ctx ends it.
func Serve(ctx context.Context, addr string, openBrowser, checkUpdates bool, interval time.Duration) error {
	key, err := uiKey()
	if err != nil {
		return err
	}
	link := fmt.Sprintf("http://%s/?k=%s", addr, key)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) && pingUI(addr) {
			return openURL(link)
		}
		return err
	}

	a := NewAgent(interval)
	if a.Configured() {
		refreshEntries()
	}
	a.start()
	ctx, quit := context.WithCancel(ctx)
	defer quit()
	var updatedTo string
	if checkUpdates {
		if u, err := newUpdater(); err != nil {
			log.Printf("updates are off: %v", err)
		} else {
			go a.updates(ctx, u, func() {
				updatedTo = u.exe
				quit()
			})
		}
	}
	srv := &http.Server{Handler: &uiServer{a: a, key: key, addr: addr, quit: quit}}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		srv.Shutdown(sctx)
		cancel()
	}()

	log.Printf("SimpleDrive Sync is running; open it at %s", link)
	if openBrowser || !a.Configured() {
		if err := openURL(link); err != nil {
			log.Printf("couldn't open a browser: %v", err)
		}
	}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	a.stop()
	if updatedTo != "" {
		return restartAs(updatedTo)
	}
	return nil
}

// The page is already open, so the restarted copy mustn't open another.
func restartAs(exe string) error {
	args := os.Args[1:]
	if !slices.Contains(args, "-no-browser") {
		args = append(args, "-no-browser")
	}
	return reexec(exe, args)
}

func pingUI(addr string) bool {
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get("http://" + addr + "/ping")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
	return string(b) == "simpledrive-sync"
}

type uiServer struct {
	a    *Agent
	key  string
	addr string
	quit func()
}

func (u *uiServer) keyOK(k string) bool {
	return subtle.ConstantTimeCompare([]byte(k), []byte(u.key)) == 1
}

func (u *uiServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")

	// A page on another site whose name resolves here still sends its own name: DNS rebinding.
	_, port, _ := net.SplitHostPort(u.addr)
	if r.Host != u.addr && r.Host != "localhost:"+port {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.URL.Path == "/ping" {
		io.WriteString(w, "simpledrive-sync")
		return
	}
	if k := r.URL.Query().Get("k"); k != "" && r.URL.Path == "/" {
		if !u.keyOK(k) {
			http.Error(w, "this link is out of date; open SimpleDrive Sync from your apps menu", http.StatusForbidden)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: uiCookie, Value: k, Path: "/", HttpOnly: true,
			SameSite: http.SameSiteStrictMode, Expires: time.Now().AddDate(10, 0, 0)})
		// Drops the key from the address bar and the history.
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	c, err := r.Cookie(uiCookie)
	if err != nil || !u.keyOK(c.Value) {
		http.Error(w, "open SimpleDrive Sync from your apps menu", http.StatusUnauthorized)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		sub, _ := fs.Sub(uiFS, "ui")
		http.FileServer(http.FS(sub)).ServeHTTP(w, r)
		return
	}
	if r.Method == http.MethodPost {
		// JSON can't be posted cross-site without a preflight, which this server never answers.
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}
	u.api(w, r)
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func replyErr(w http.ResponseWriter, err error) {
	reply(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "needCode": errors.As(err, new(codeError))})
}

func (u *uiServer) api(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Server, Username, Password, Code, Device, Dir string
		Hash                                          string
		Autostart                                     bool
		On                                            bool
		Target, Path                                  string
	}
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil && err != io.EOF {
			replyErr(w, errors.New("bad request"))
			return
		}
	} else if r.URL.Path != "/api/status" {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var err error
	switch r.URL.Path {
	case "/api/status":
		reply(w, http.StatusOK, u.a.Status())
		return
	case "/api/setup":
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		err = u.a.Setup(ctx, body.Server, body.Username, body.Password, body.Code, body.Device, body.Dir)
		cancel()
		if err == nil {
			if e := installMenuEntry(); e != nil {
				log.Printf("adding to the apps menu: %v", e)
			}
			err = setAutostart(body.Autostart)
		}
	case "/api/sync-now":
		u.a.SyncNow()
	case "/api/pause":
		err = u.a.SetPaused(true)
	case "/api/resume":
		err = u.a.SetPaused(false)
	case "/api/autostart":
		err = setAutostart(body.On)
	case "/api/signout":
		err = u.a.SignOut(r.Context())
	case "/api/update":
		u.a.InstallUpdate(body.Hash)
	case "/api/quit":
		reply(w, http.StatusOK, map[string]string{"status": "ok"})
		go u.quit()
		return
	case "/api/pick":
		dir, ok, perr := pickFolder(r.Context(), strings.TrimSuffix(body.Path, "/"))
		if perr != nil {
			replyErr(w, perr)
			return
		}
		reply(w, http.StatusOK, map[string]any{"dir": dir, "ok": ok})
		return
	case "/api/open":
		err = u.open(body.Target, body.Path)
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		replyErr(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]string{"status": "ok"})
}

// open shows the synced folder, the drive in the browser, or the folder holding a synced file.
func (u *uiServer) open(target, rel string) error {
	dir := u.a.dir()
	if dir == "" {
		return errors.New("not set up")
	}
	switch target {
	case "folder":
		return openURL(dir)
	case "drive":
		return openURL(u.a.server())
	case "file":
		clean, ok := syncproto.CleanPath(rel)
		if !ok {
			return errors.New("bad path")
		}
		return openURL(filepath.Dir(filepath.Join(dir, filepath.FromSlash(clean))))
	}
	return errors.New("bad target")
}
