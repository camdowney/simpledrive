package handler

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"simpledrive/internal/config"
)

// device is a sync client's login. Only the token's hash is stored, so devices.json grants nothing.
type device struct {
	Name      string    `json:"name"`
	TokenHash string    `json:"tokenHash"`
	Created   time.Time `json:"created"`
	Login     string    `json:"login,omitempty"`
}

// DeviceInfo is what the devices command prints; it has no token material to leak.
type DeviceInfo struct {
	Name    string
	Created time.Time
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func writeDevices(path string, devs []device) error {
	data, err := json.MarshalIndent(devs, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data)
}

// deviceFor returns the device a bearer token belongs to, or nil.
func (s *server) deviceFor(r *http.Request) *device {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return nil
	}
	want := tokenHash(token)
	s.devicesMu.Lock()
	devs, err := s.devicesCache.load(s.cfg.DevicesPath)
	s.devicesMu.Unlock()
	if err != nil {
		return nil
	}
	for i := range devs {
		if devs[i].TokenHash == want && (devs[i].Login == "" || devs[i].Login == loginTag(s.cfg)) {
			return &devs[i]
		}
	}
	return nil
}

// dropOldLogins signs out devices from before a password change, which only takes effect on a restart.
func (s *server) dropOldLogins() {
	s.devicesMu.Lock()
	defer s.devicesMu.Unlock()
	devs, err := s.devicesCache.load(s.cfg.DevicesPath)
	if err != nil {
		log.Printf("devices: %v", err)
		return
	}
	login, changed := loginTag(s.cfg), false
	kept := devs[:0]
	for _, d := range devs {
		if d.Login != "" && d.Login != login {
			log.Printf("signed out %q: the password changed", d.Name)
			changed = true
			continue
		}
		// Devices from before this check existed can't be judged, so they count from here.
		changed = changed || d.Login == ""
		d.Login = login
		kept = append(kept, d)
	}
	if !changed {
		return
	}
	s.devicesCache.forget()
	if err := writeDevices(s.cfg.DevicesPath, kept); err != nil {
		log.Printf("devices: %v", err)
	}
}

// A device token opens only the sync routes, so a stolen one can't mint links or empty the trash.
func (s *server) requireDevice(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.deviceFor(r) == nil {
			jsonErr(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// syncLoginHandler — POST /api/sync/login. Re-login under a name replaces that device's token.
func (s *server) syncLoginHandler(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxLoginBody)
	release, ok := s.limiter.Allow(r)
	if !ok {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return
	}
	defer release()
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Device   string `json:"device"`
		Code     string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, "bad request", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(body.Device)
	if name == "" || len(name) > 64 {
		jsonErr(w, "device name must be 1-64 characters", http.StatusBadRequest)
		return
	}
	if !s.checkCredentials(w, r, body.Username, body.Password) || !s.secondStep(w, r, body.Code, false) {
		return
	}
	s.limiter.Reset(r)

	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}
	token := hex.EncodeToString(b)

	s.devicesMu.Lock()
	defer s.devicesMu.Unlock()
	devs, err := s.devicesCache.load(s.cfg.DevicesPath)
	if err != nil {
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}
	kept := devs[:0]
	for _, d := range devs {
		if d.Name != name {
			kept = append(kept, d)
		}
	}
	kept = append(kept, device{Name: name, TokenHash: tokenHash(token), Created: time.Now().UTC(), Login: loginTag(s.cfg)})
	s.devicesCache.forget()
	if err := writeDevices(s.cfg.DevicesPath, kept); err != nil {
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": token})
}

// syncLogoutHandler — POST /api/sync/logout, a device signing itself out.
func (s *server) syncLogoutHandler(w http.ResponseWriter, r *http.Request) {
	d := s.deviceFor(r)
	s.devicesMu.Lock()
	defer s.devicesMu.Unlock()
	devs, err := s.devicesCache.load(s.cfg.DevicesPath)
	if err != nil {
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}
	kept := devs[:0]
	for _, x := range devs {
		if x.TokenHash != d.TokenHash {
			kept = append(kept, x)
		}
	}
	s.devicesCache.forget()
	if err := writeDevices(s.cfg.DevicesPath, kept); err != nil {
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ListDevices reads devices.json for the devices command, which runs beside the live server.
func ListDevices(cfg *config.Config) ([]DeviceInfo, error) {
	var c jsonCache[device]
	devs, err := c.load(cfg.DevicesPath)
	if err != nil {
		return nil, err
	}
	out := make([]DeviceInfo, len(devs))
	for i, d := range devs {
		out[i] = DeviceInfo{Name: d.Name, Created: d.Created}
	}
	return out, nil
}

// RevokeDevice takes effect on the server's next request: it re-reads devices.json when it changes.
func RevokeDevice(cfg *config.Config, name string) error {
	var c jsonCache[device]
	devs, err := c.load(cfg.DevicesPath)
	if err != nil {
		return err
	}
	kept := devs[:0]
	for _, d := range devs {
		if d.Name != name {
			kept = append(kept, d)
		}
	}
	if len(kept) == len(devs) {
		return fmt.Errorf("no device named %q", name)
	}
	if err := writeDevices(cfg.DevicesPath, kept); err != nil {
		return err
	}
	return ownAsConfig(cfg, cfg.DevicesPath)
}
