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

// check returns the server's binary when it differs from the running one, without downloading it.
func (u *updater) check(ctx context.Context, a *api) (*syncproto.BinaryInfo, error) {
	info, err := a.binaryInfo(ctx)
	if errors.Is(err, errNoBinary) {
		return nil, nil
	}
	if err != nil || info.Hash == u.self {
		return nil, err
	}
	if info.OS != runtime.GOOS || info.Arch != runtime.GOARCH {
		return nil, fmt.Errorf("the server runs version %s, built for %s/%s; update this computer's copy by hand",
			info.Version, info.OS, info.Arch)
	}
	return &info, nil
}

// fetch puts the binary that was agreed to, and no other, in place of u.exe.
func (u *updater) fetch(ctx context.Context, a *api, info *syncproto.BinaryInfo) error {
	tmp, err := os.CreateTemp(filepath.Dir(u.exe), ".simpledrive-update-*")
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("version %s is out, but %s isn't writable by you; update it by hand",
			info.Version, u.exe)
	}
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	sent, err := a.binary(ctx, io.MultiWriter(tmp, h))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("downloading version %s: %w", info.Version, err)
	}
	// The server may have been redeployed since; the next check offers the new one.
	if got := hex.EncodeToString(h.Sum(nil)); got != sent || got != info.Hash {
		return fmt.Errorf("version %s didn't download intact, or the server has moved on; try again", info.Version)
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	if err := u.verify(tmp.Name()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), u.exe); err != nil {
		return err
	}
	log.Printf("updated to version %s from the server", info.Version)
	return nil
}

// updates offers the server's binary when it differs; restart runs once one is agreed to and in place.
func (a *Agent) updates(ctx context.Context, u *updater, restart func()) {
	t := time.NewTimer(updateFirst)
	defer t.Stop()
	told := ""
	for {
		agreed := ""
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.updateKick:
		case agreed = <-a.install:
		}
		a.mu.Lock()
		cfg := a.cfg
		a.mu.Unlock()
		if cfg != nil {
			api := newAPI(cfg.Server, cfg.Token)
			info, err := u.check(ctx, api)
			if err == nil && info != nil && info.Hash == agreed {
				if err = u.fetch(ctx, api, info); err == nil {
					restart()
					return
				}
			}
			note := ""
			if err != nil {
				note = err.Error()
				log.Printf("update: %v", err)
			}
			a.mu.Lock()
			a.updateNote, a.update, a.installing = note, info, false
			a.mu.Unlock()
			if info != nil && info.Hash != told {
				told = info.Hash
				notify("Version " + info.Version + " is ready. Open SimpleDrive Sync to install it.")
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

// InstallUpdate agrees to one exact binary, by hash, so the server can't swap in another afterwards.
func (a *Agent) InstallUpdate(hash string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.update == nil || a.update.Hash != hash {
		return
	}
	select {
	case a.install <- hash:
		a.installing = true
	default:
	}
}

// The page is rarely open, so without this an update could wait unseen; no notify-send is fine.
var notify = func(msg string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	exec.CommandContext(ctx, "notify-send", "--app-name=SimpleDrive Sync", "SimpleDrive Sync", msg).Run()
}
