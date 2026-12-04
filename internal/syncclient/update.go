package syncclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"simpledrive/internal/syncproto"
)

const (
	updateFirst = 30 * time.Second
	updateEvery = time.Hour
)

type updater struct {
	exe    string // the file to replace
	self   string // hash of the binary running now
	verify func(path string) error
}

func newUpdater() (*updater, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return nil, err
	}
	self, err := syncproto.SelfHash()
	if err != nil {
		return nil, err
	}
	return &updater{exe: exe, self: self, verify: runsVersion}, nil
}

// A download that passed its hash can still be a binary this machine can't run.
func runsVersion(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").CombinedOutput()
	if err != nil {
		return fmt.Errorf("the new version didn't start: %v %s", err, out)
	}
	return nil
}

// fetch puts the server's binary in place of u.exe when it differs; true means it did.
func (u *updater) fetch(ctx context.Context, a *api) (bool, error) {
	info, err := a.binaryInfo(ctx)
	if errors.Is(err, errNoBinary) {
		return false, nil
	}
	if err != nil || info.Hash == u.self {
		return false, err
	}
	if info.OS != runtime.GOOS || info.Arch != runtime.GOARCH {
		return false, fmt.Errorf("the server runs version %s, built for %s/%s; update this computer's copy by hand",
			info.Version, info.OS, info.Arch)
	}
	tmp, err := os.CreateTemp(filepath.Dir(u.exe), ".simpledrive-update-*")
	if errors.Is(err, fs.ErrPermission) {
		return false, fmt.Errorf("version %s is out, but %s isn't writable by you; update it by hand",
			info.Version, u.exe)
	}
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	sent, err := a.binary(ctx, io.MultiWriter(tmp, h))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return false, fmt.Errorf("downloading version %s: %w", info.Version, err)
	}
	// The server may have been redeployed between the two requests; the next check catches up.
	if got := hex.EncodeToString(h.Sum(nil)); got != sent || got != info.Hash {
		return false, fmt.Errorf("version %s didn't download intact; will retry", info.Version)
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return false, err
	}
	if err := u.verify(tmp.Name()); err != nil {
		return false, err
	}
	if err := os.Rename(tmp.Name(), u.exe); err != nil {
		return false, err
	}
	log.Printf("updated to version %s from the server", info.Version)
	return true, nil
}

// updates keeps this copy on the server's binary; restart runs once one is in place.
func (a *Agent) updates(ctx context.Context, u *updater, restart func()) {
	t := time.NewTimer(updateFirst)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.updateKick:
		}
		a.mu.Lock()
		cfg := a.cfg
		a.mu.Unlock()
		if cfg != nil {
			done, err := u.fetch(ctx, newAPI(cfg.Server, cfg.Token))
			note := ""
			if err != nil {
				note = err.Error()
				log.Printf("update: %v", err)
			}
			a.mu.Lock()
			a.updateNote = note
			a.mu.Unlock()
			if done {
				restart()
				return
			}
		}
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
		t.Reset(updateEvery)
	}
}
