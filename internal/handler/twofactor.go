package handler

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"log"
	"math/big"
	"net/http"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"simpledrive/internal/config"

	"github.com/boombuler/barcode"
	"github.com/boombuler/barcode/qr"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

const (
	trustCookie    = "sd_trusted"
	trustFor       = 30 * 24 * time.Hour
	maxTrusted     = 20
	backupCodes    = 10
	backupDigits   = 12
	codeStep       = 30
	secretLen      = 32
	codeFailWindow = time.Hour
	// Across all addresses, so many machines sharing a stolen password can't guess a code between them.
	maxCodeFails = 20
)

type trustedBrowser struct {
	Hash    string    `json:"hash"`
	Login   string    `json:"login"`
	Expires time.Time `json:"expires"`
}

type twoFactor struct {
	Secret   string           `json:"secret"`
	LastStep int64            `json:"lastStep"`
	Backup   []string         `json:"backup"`
	Trusted  []trustedBrowser `json:"trusted"`
}

// loginTag changes with the password, which is what ends the logins made under the old one.
func loginTag(cfg *config.Config) string {
	sum := sha256.Sum256([]byte("login:" + cfg.PasswordHash))
	return hex.EncodeToString(sum[:8])
}

// A nil result is two-factor login being off; a file that can't be read must refuse logins instead.
func readTwoFactor(path string) (*twoFactor, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var tf twoFactor
	if err := json.Unmarshal(data, &tf); err != nil {
		return nil, err
	}
	if tf.Secret == "" {
		return nil, errors.New("no secret in " + path)
	}
	return &tf, nil
}

func writeTwoFactor(path string, tf *twoFactor) error {
	data, err := json.MarshalIndent(tf, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data)
}

// use spends a code: an app code's time step and a backup code each work once.
func (tf *twoFactor) use(code string, now time.Time) bool {
	code = strings.Map(func(r rune) rune {
		if r < '0' || r > '9' {
			return -1
		}
		return r
	}, code)
	if len(code) == backupDigits {
		i := slices.Index(tf.Backup, tokenHash(code))
		if i < 0 {
			return false
		}
		tf.Backup = slices.Delete(tf.Backup, i, i+1)
		return true
	}
	step := now.Unix() / codeStep
	// One step either side allows for a phone's clock being off.
	for t := step - 1; t <= step+1; t++ {
		if t <= tf.LastStep {
			continue
		}
		want, err := totp.GenerateCodeCustom(tf.Secret, time.Unix(t*codeStep, 0), totp.ValidateOpts{
			Period: codeStep, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
		if err == nil && subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			tf.LastStep = t
			return true
		}
	}
	return false
}

func (tf *twoFactor) trusts(r *http.Request, login string) bool {
	c, err := r.Cookie(trustCookie)
	if err != nil {
		return false
	}
	want := tokenHash(c.Value)
	return slices.ContainsFunc(tf.Trusted, func(b trustedBrowser) bool {
		return b.Hash == want && b.Login == login && time.Now().Before(b.Expires)
	})
}

func needCode(w http.ResponseWriter, msg string) {
	writeJSON(w, http.StatusUnauthorized, map[string]any{"error": msg, "needCode": true})
}

// secondStep answers a missing or wrong code itself; the password has already been checked.
func (s *server) secondStep(w http.ResponseWriter, r *http.Request, code string, remember bool) bool {
	s.twoFactorMu.Lock()
	defer s.twoFactorMu.Unlock()
	tf, err := readTwoFactor(s.cfg.TwoFactorPath)
	if err != nil {
		log.Printf("two-factor: refusing logins: %v", err)
		jsonErr(w, "two-factor login is broken; see the server's log", http.StatusInternalServerError)
		return false
	}
	if tf == nil {
		return true
	}
	login, now := loginTag(s.cfg), time.Now()
	if tf.trusts(r, login) {
		return true
	}
	if code == "" {
		needCode(w, "enter the code from your authenticator app")
		return false
	}
	if now.Sub(s.codeFailsSince) > codeFailWindow {
		s.codeFails, s.codeFailsSince = 0, now
	}
	if s.codeFails >= maxCodeFails {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return false
	}
	if !tf.use(code, now) {
		s.codeFails++
		log.Print("right password but wrong two-factor code")
		s.limiter.RecordFail(r)
		needCode(w, "that code didn't work")
		return false
	}
	token := ""
	if remember {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			jsonErr(w, "server error", http.StatusInternalServerError)
			return false
		}
		token = hex.EncodeToString(b)
		tf.Trusted = slices.DeleteFunc(tf.Trusted, func(b trustedBrowser) bool {
			return b.Login != login || now.After(b.Expires)
		})
		tf.Trusted = append(tf.Trusted, trustedBrowser{tokenHash(token), login, now.Add(trustFor)})
		tf.Trusted = tf.Trusted[max(0, len(tf.Trusted)-maxTrusted):]
	}
	// Unsaved, the code could be used again.
	if err := writeTwoFactor(s.cfg.TwoFactorPath, tf); err != nil {
		log.Printf("two-factor: %v", err)
		jsonErr(w, "server error", http.StatusInternalServerError)
		return false
	}
	if token != "" {
		http.SetCookie(w, &http.Cookie{Name: trustCookie, Value: token, Path: "/api/auth/login",
			Expires: now.Add(trustFor), HttpOnly: true, Secure: s.secureRequest(r), SameSite: http.SameSiteStrictMode})
	}
	return true
}

// NewTwoFactorKey returns the secret and the otpauth link that authenticator apps scan.
func NewTwoFactorKey(cfg *config.Config) (secret, link string, err error) {
	k, err := totp.Generate(totp.GenerateOpts{Issuer: "SimpleDrive", AccountName: cfg.Username})
	if err != nil {
		return "", "", err
	}
	return k.Secret(), k.URL(), nil
}

func TwoFactorOn(cfg *config.Config) bool {
	_, err := os.Stat(cfg.TwoFactorPath)
	return !errors.Is(err, os.ErrNotExist)
}

// EnableTwoFactor turns it on once code shows the app has the secret; ok=false is a wrong code.
func EnableTwoFactor(cfg *config.Config, secret, code string) (codes []string, ok bool, err error) {
	tf := &twoFactor{Secret: secret}
	if len(secret) != secretLen || !tf.use(code, time.Now()) {
		return nil, false, nil
	}
	limit := new(big.Int).Exp(big.NewInt(10), big.NewInt(backupDigits), nil)
	for range backupCodes {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return nil, false, err
		}
		c := fmt.Sprintf("%0*d", backupDigits, n)
		tf.Backup = append(tf.Backup, tokenHash(c))
		codes = append(codes, c[:4]+"-"+c[4:8]+"-"+c[8:])
	}
	if err := writeTwoFactor(cfg.TwoFactorPath, tf); err != nil {
		return nil, false, err
	}
	return codes, true, ownAsConfig(cfg, cfg.TwoFactorPath)
}

// twoFactorRequest reads a body and checks its password: an open session alone mustn't set this up.
func (s *server) twoFactorRequest(w http.ResponseWriter, r *http.Request) (secret, code string, ok bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxLoginBody)
	release, ok := s.limiter.Allow(r)
	if !ok {
		jsonErr(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return "", "", false
	}
	defer release()
	var body struct{ Password, Secret, Code string }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, "bad request", http.StatusBadRequest)
		return "", "", false
	}
	if !s.passwordOK(body.Password) {
		s.limiter.RecordFail(r)
		// Not 401, which the page takes as being signed out.
		jsonErr(w, "Wrong password.", http.StatusForbidden)
		return "", "", false
	}
	if TwoFactorOn(s.cfg) {
		jsonErr(w, "2FA is already on.", http.StatusConflict)
		return "", "", false
	}
	return body.Secret, body.Code, true
}

func (s *server) twoFactorStatusHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"on": TwoFactorOn(s.cfg)})
}

func (s *server) twoFactorStartHandler(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.twoFactorRequest(w, r); !ok {
		return
	}
	secret, link, err := NewTwoFactorKey(s.cfg)
	if err != nil {
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}
	img, err := qrPNG(link)
	if err != nil {
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"secret": secret, "qr": img})
}

func (s *server) twoFactorEnableHandler(w http.ResponseWriter, r *http.Request) {
	s.twoFactorMu.Lock()
	defer s.twoFactorMu.Unlock()
	secret, code, ok := s.twoFactorRequest(w, r)
	if !ok {
		return
	}
	codes, ok, err := EnableTwoFactor(s.cfg, secret, code)
	if err != nil {
		log.Printf("two-factor: %v", err)
		jsonErr(w, "server error", http.StatusInternalServerError)
		return
	}
	if !ok {
		jsonErr(w, "That code didn't work.", http.StatusBadRequest)
		return
	}
	log.Print("two-factor login turned on")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"codes": codes})
}

func qrPNG(text string) ([]byte, error) {
	code, err := qr.Encode(text, qr.M, qr.Auto)
	if err != nil {
		return nil, err
	}
	size := code.Bounds().Dx() * 6
	if code, err = barcode.Scale(code, size, size); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	err = png.Encode(&buf, code)
	return buf.Bytes(), err
}

func DisableTwoFactor(cfg *config.Config) error { return os.Remove(cfg.TwoFactorPath) }

// ownAsConfig keeps a file written under sudo readable by the server's own user.
func ownAsConfig(cfg *config.Config, path string) error {
	fi, err := os.Stat(cfg.Path)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || os.Geteuid() != 0 {
		return nil
	}
	return os.Chown(path, int(st.Uid), int(st.Gid))
}
