package handler

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func (s *server) loginHandler(w http.ResponseWriter, r *http.Request) {

	release, ok := s.limiter.Allow(r)
	if !ok {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return
	}
	defer release()

	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	if !s.checkCredentials(w, r, body.Username, body.Password) {
		return
	}
	token, err := s.sessions.Create()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	s.setSessionCookies(w, r, token, time.Now().Add(time.Duration(s.cfg.SessionHours)*time.Hour))
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// checkCredentials answers a wrong login itself; the caller has already passed the rate limiter.
func (s *server) checkCredentials(w http.ResponseWriter, r *http.Request, username, password string) bool {
	// Always run bcrypt (even on username mismatch) so timing hides which field was wrong.
	userOK := subtle.ConstantTimeCompare([]byte(username), []byte(s.cfg.Username)) == 1
	passOK := bcrypt.CompareHashAndPassword([]byte(s.cfg.PasswordHash), []byte(password)) == nil
	if !userOK || !passOK {
		s.limiter.RecordFail(r)
		http.Error(w, "invalid username or password", http.StatusUnauthorized)
		return false
	}
	s.limiter.Reset(r)
	return true
}

func (s *server) setSessionCookies(w http.ResponseWriter, r *http.Request, token string, expires time.Time) {
	secure := s.secureRequest(r)
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    token,
		Path:     "/",
		Expires:  expires,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     hintCookie,
		Value:    "1",
		Path:     "/",
		Expires:  expires,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *server) logoutHandler(w http.ResponseWriter, r *http.Request) {
	s.sessions.Delete(s.sessionToken(r))
	http.SetCookie(w, &http.Cookie{
		Name:    cookieName,
		Value:   "",
		Path:    "/",
		Expires: time.Unix(0, 0),
		MaxAge:  -1,
	})
	http.SetCookie(w, &http.Cookie{
		Name:    hintCookie,
		Value:   "",
		Path:    "/",
		Expires: time.Unix(0, 0),
		MaxAge:  -1,
	})
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) statusHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
