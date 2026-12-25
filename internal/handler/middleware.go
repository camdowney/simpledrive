package handler

import (
	"context"
	"net/http"
)

const cookieName = "sd_session"

// hintCookie: non-HttpOnly UI signal for boot.js to pick the initial view. No auth weight.
const hintCookie = "sd_authed"

// shareCookie carries the token of the share link this browser last opened.
const shareCookie = "sd_share"

type ctxKey int

const shareCtxKey ctxKey = 0

// shareOf returns the share this request is confined to, or nil for the owner's own session.
func shareOf(r *http.Request) *share {
	sh, _ := r.Context().Value(shareCtxKey).(*share)
	return sh
}

// Each owner request slides the session forward, re-issuing the cookie when it has fallen behind.
func (s *server) ownerSession(w http.ResponseWriter, r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	ok, reissue := s.sessions.Touch(c.Value)
	if ok && !reissue.IsZero() {
		s.setSessionCookies(w, r, c.Value, reissue)
	}
	return ok
}

// The method a route answers is a property of the route, so it is gated at registration.
func requireMethod(method string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		next(w, r)
	}
}

func get(next http.HandlerFunc) http.HandlerFunc {
	return requireMethod(http.MethodGet, next)
}

func post(next http.HandlerFunc) http.HandlerFunc {
	return requireMethod(http.MethodPost, next)
}

func (s *server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.ownerSession(w, r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// Browsers mark where a request came from; other clients send nothing, and carry no cookies either.
func refuseOtherSites(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		site := r.Header.Get("Sec-Fetch-Site")
		if r.Method != http.MethodGet && r.Method != http.MethodHead &&
			(site == "cross-site" || site == "same-site") {
			jsonErr(w, "request came from another site", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireAccess admits the owner, or a share link whose mode reaches the level this route needs.
func (s *server) requireAccess(next http.HandlerFunc, level access) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.ownerSession(w, r) {
			next(w, r)
			return
		}
		c, err := r.Cookie(shareCookie)
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		sh, err := s.lookupShare(c.Value)
		if err != nil {
			http.Error(w, "server error", http.StatusInternalServerError)
			return
		}
		if sh == nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !sh.allows(level) {
			jsonErr(w, sh.refusal(), http.StatusForbidden)
			return
		}
		// Every write route takes a small JSON body, the editor's file being the largest.
		if level == accessWrite {
			r.Body = http.MaxBytesReader(w, r.Body, maxEditableSize)
		}
		next(w, r.WithContext(context.WithValue(r.Context(), shareCtxKey, sh)))
	}
}

func (s *server) sessionToken(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	return c.Value
}

// The flag only narrows where a cookie may travel, so a forged hint costs its sender their own login.
func (s *server) secureRequest(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}
