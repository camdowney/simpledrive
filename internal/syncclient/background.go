package syncclient

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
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

// Background restarts the sync detached, so closing the terminal doesn't end it.
func Background(args []string) error {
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
	exe, err := os.Executable()
	if err != nil {
		return err
	}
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
