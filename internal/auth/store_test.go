package auth

import (
	"testing"
	"time"
)

func TestSessionEndsHoweverBusy(t *testing.T) {
	s := NewStore(48 * time.Hour)
	tok, _, _ := s.Create()
	s.sessions[tok].created = time.Now().Add(-maxAge + time.Hour)
	if ok, _ := s.Touch(tok); !ok {
		t.Fatal("ended early")
	}
	if left := time.Until(s.sessions[tok].expires); left > time.Hour {
		t.Fatalf("use pushed the end out to %v", left)
	}
	s.sessions[tok].created = time.Now().Add(-maxAge)
	s.Touch(tok)
	if ok, _ := s.Touch(tok); ok {
		t.Fatal("outlived the limit")
	}
	if _, exp, _ := NewStore(maxAge * 2).Create(); time.Until(exp) > maxAge {
		t.Fatal("a long session_hours got past the limit")
	}
}
