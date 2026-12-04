package syncclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"simpledrive/internal/syncproto"
)

func TestUpdateFollowsServerBinary(t *testing.T) {
	r := newRig(t)
	a := r.device("laptop")
	exe := filepath.Join(t.TempDir(), "simpledrive")
	if err := os.WriteFile(exe, []byte("an older build"), 0o755); err != nil {
		t.Fatal(err)
	}
	verified := ""
	u := &updater{exe: exe, self: "older", verify: func(p string) error { verified = p; return nil }}

	ctx := context.Background()
	done, err := u.fetch(ctx, a.api)
	if err != nil || !done || verified == "" {
		t.Fatalf("fetch: done=%v err=%v verified=%q", done, err, verified)
	}
	want, _ := syncproto.SelfHash()
	got, _ := syncproto.HashFile(exe)
	if got != want {
		t.Fatal("the binary in place isn't the server's")
	}
	if fi, _ := os.Stat(exe); fi.Mode().Perm()&0o100 == 0 {
		t.Fatal("the new binary isn't executable")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".simpledrive-update-*")); len(left) > 0 {
		t.Fatalf("download left behind: %v", left)
	}

	u.self = want
	if done, err := u.fetch(ctx, a.api); done || err != nil {
		t.Fatalf("already current, yet done=%v err=%v", done, err)
	}

	// A binary that won't run stays out of place.
	u.self = "older"
	os.WriteFile(exe, []byte("an older build"), 0o755)
	u.verify = func(string) error { return os.ErrInvalid }
	if done, err := u.fetch(ctx, a.api); done || err == nil {
		t.Fatalf("unrunnable binary: done=%v err=%v", done, err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "an older build" {
		t.Fatal("an unverified binary replaced the old one")
	}
}

func TestUpdateQuietOnOldServer(t *testing.T) {
	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	u := &updater{exe: filepath.Join(t.TempDir(), "x"), self: "a", verify: func(string) error { return nil }}
	if done, err := u.fetch(context.Background(), newAPI(old.URL, "t")); done || err != nil {
		t.Fatalf("done=%v err=%v", done, err)
	}
}
