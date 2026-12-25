package auth

import (
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	maxFails   = 5
	lockoutDur = 15 * time.Minute
	failWindow = 10 * time.Minute
)

type attempt struct {
	count    int
	inflight int
	first    time.Time
	lockedAt time.Time
}

type RateLimiter struct {
	mu       sync.Mutex
	attempts map[string]*attempt
}

func NewRateLimiter() *RateLimiter {
	r := &RateLimiter{attempts: make(map[string]*attempt)}
	go r.cleanup()
	return r
}

// remoteIP keys the lockout: a forged header would buy a fresh bucket, so only a local proxy is heard.
func (r *RateLimiter) remoteIP(req *http.Request) string {
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err != nil {
		host = req.RemoteAddr
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return host
	}
	return forwardedFor(req, host)
}

// bucket groups an IPv6 /64, which one customer holds whole and could otherwise hop through.
func (r *RateLimiter) bucket(req *http.Request) string {
	host := r.remoteIP(req)
	ip := net.ParseIP(host)
	if ip == nil || ip.To4() != nil {
		return host
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// A client sends an X-Forwarded-For of its own that the proxy appends to, so the proxy's entry is
// the last. X-Real-IP is read only when no chain arrived, since a proxy may pass a forged one on.
func forwardedFor(req *http.Request, fallback string) string {
	if chain := req.Header.Get("X-Forwarded-For"); chain != "" {
		last := chain[strings.LastIndexByte(chain, ',')+1:]
		if ip := net.ParseIP(strings.TrimSpace(last)); ip != nil {
			return ip.String()
		}
		return fallback
	}
	if ip := net.ParseIP(strings.TrimSpace(req.Header.Get("X-Real-IP"))); ip != nil {
		return ip.String()
	}
	return fallback
}

// Allow reserves a try until release, so a burst sent during the bcrypt check can't outrun maxFails.
func (r *RateLimiter) Allow(req *http.Request) (release func(), ok bool) {
	ip := r.bucket(req)
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	a := r.attempts[ip]
	if a != nil {
		if !a.lockedAt.IsZero() && now.Before(a.lockedAt.Add(lockoutDur)) {
			return nil, false
		}
		if now.After(a.first.Add(failWindow)) {
			a.count, a.first, a.lockedAt = 0, now, time.Time{}
		}
	} else {
		a = &attempt{first: now}
		r.attempts[ip] = a
	}
	if a.count+a.inflight >= maxFails {
		return nil, false
	}
	a.inflight++

	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			if r.attempts[ip] == a {
				a.inflight--
			}
			r.mu.Unlock()
		})
	}, true
}

func (r *RateLimiter) RecordFail(req *http.Request) {
	log.Printf("failed login from %s", r.remoteIP(req))
	ip := r.bucket(req)
	r.mu.Lock()
	defer r.mu.Unlock()

	a, ok := r.attempts[ip]
	if !ok {
		r.attempts[ip] = &attempt{count: 1, first: time.Now()}
		return
	}
	a.count++
	if a.count >= maxFails {
		a.lockedAt = time.Now()
	}
}

func (r *RateLimiter) Reset(req *http.Request) {
	ip := r.bucket(req)
	r.mu.Lock()
	delete(r.attempts, ip)
	r.mu.Unlock()
}

func (r *RateLimiter) cleanup() {
	t := time.NewTicker(30 * time.Minute)
	for range t.C {
		now := time.Now()
		r.mu.Lock()
		for ip, a := range r.attempts {
			if a.inflight > 0 {
				continue
			}
			if a.lockedAt.IsZero() && now.After(a.first.Add(failWindow)) {
				delete(r.attempts, ip)
			} else if !a.lockedAt.IsZero() && now.After(a.lockedAt.Add(lockoutDur)) {
				delete(r.attempts, ip)
			}
		}
		r.mu.Unlock()
	}
}
