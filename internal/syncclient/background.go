package syncclient

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"simpledrive/internal/syncproto"
)

const bgEnv = "SIMPLEDRIVE_SYNC_BG"

const maxLog = 5 << 20

func LogPath() (string, error) {
	sp, err := statePath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(sp), "sync.log"), nil
}

// InBackground reports whether this process is the copy Background started.
func InBackground() bool { return os.Getenv(bgEnv) != "" }

func installedPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "bin", "simpledrive"), nil
}

// Install copies this binary to ~/.local/bin, so the one it was started from can be deleted.
func Install() (string, error) {
	dst, err := installedPath()
	if err != nil {
		return "", err
	}
	self, err := syncproto.SelfHash()
	if err != nil {
		return "", err
	}
	if have, err := syncproto.HashFile(dst); err == nil && have == self {
		return dst, nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	src, err := os.Open(syncproto.SelfPath())
	if err != nil {
		return "", err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".simpledrive-install-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, src)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o755)
	}
	// A copy already running keeps its own file: renaming over it leaves that intact.
	if err == nil {
		err = os.Rename(tmp.Name(), dst)
	}
	if err != nil {
		return "", err
	}
	return dst, nil
}

// Background restarts the sync from exe, detached, so closing the terminal doesn't end it.
func Background(exe string, args []string) error {
	lp, err := LogPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(lp), 0o700); err != nil {
		return err
	}
	if fi, err := os.Stat(lp); err == nil && fi.Size() > maxLog {
		os.Rename(lp, lp+".1")
	}
	logf, err := os.OpenFile(lp, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), bgEnv+"=1")
	cmd.Stdout, cmd.Stderr = logf, logf
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	// A start that fails does so at once; past this, it's running and the terminal can go.
	select {
	case err := <-exited:
		if err != nil {
			return fmt.Errorf("SimpleDrive Sync stopped (%v); see %s", err, lp)
		}
	case <-time.After(1500 * time.Millisecond):
	}
	return nil
}
