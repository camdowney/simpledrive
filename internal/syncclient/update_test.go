package syncclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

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
	done, err := tryUpdate(ctx, u, a.api)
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
	if done, err := tryUpdate(ctx, u, a.api); done || err != nil {
		t.Fatalf("already current, yet done=%v err=%v", done, err)
	}

	// A binary that won't run stays out of place.
	u.self = "older"
	os.WriteFile(exe, []byte("an older build"), 0o755)
	u.verify = func(string) error { return os.ErrInvalid }
	if done, err := tryUpdate(ctx, u, a.api); done || err == nil {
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
	if done, err := tryUpdate(context.Background(), u, newAPI(old.URL, "t")); done || err != nil {
		t.Fatalf("done=%v err=%v", done, err)
	}
}

func tryUpdate(ctx context.Context, u *updater, a *api) (bool, error) {
	info, err := u.check(ctx, a)
	if err != nil || info == nil {
		return false, err
	}
	err = u.fetch(ctx, a, info)
	return err == nil, err
}

func TestUpdateWaitsForYes(t *testing.T) {
	r := newRig(t)
	exe := filepath.Join(t.TempDir(), "simpledrive")
	os.WriteFile(exe, []byte("an older build"), 0o755)
	told := make(chan string, 5)
	old := notify
	notify = func(m string) { told <- m }
	t.Cleanup(func() { notify = old })

	a := &Agent{cfg: r.device("laptop").cfg, updateKick: make(chan struct{}, 1), install: make(chan string, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	restarted := make(chan struct{})
	u := &updater{exe: exe, self: "older", verify: func(string) error { return nil }}
	go a.updates(ctx, u, func() { close(restarted) })

	a.updateKick <- struct{}{}
	<-told
	st := a.Status()
	if st.Update == nil {
		t.Fatal("nothing offered")
	}
	a.InstallUpdate("another binary")
	a.updateKick <- struct{}{}
	time.Sleep(200 * time.Millisecond)
	if b, _ := os.ReadFile(exe); string(b) != "an older build" {
		t.Fatal("installed without a yes")
	}
	if len(told) > 0 {
		t.Fatal("notified twice about one version")
	}
	a.InstallUpdate(st.Update.Hash)
	select {
	case <-restarted:
	case <-time.After(10 * time.Second):
		t.Fatal("never installed")
	}
	want, _ := syncproto.SelfHash()
	if got, _ := syncproto.HashFile(exe); got != want {
		t.Fatal("the binary in place isn't the one agreed to")
	}
}
