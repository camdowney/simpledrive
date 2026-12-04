package syncclient

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"simpledrive/internal/syncproto"
)

// Config is the desktop's sync setup, written by `simpledrive sync init`.
type Config struct {
	Server string `json:"server"`
	Device string `json:"device"`
	Token  string `json:"token"`
	Dir    string `json:"dir"`
	Paused bool   `json:"paused,omitempty"`
}

// localRec caches a local file's hash against the stat fingerprint it was taken at.
type localRec struct {
	Size  int64  `json:"s"`
	MTime int64  `json:"m"`
	Ino   uint64 `json:"i"`
	Hash  string `json:"h"`
}

// Base is the last version both sides agreed on: it tells an edit on one side from a delete.
type state struct {
	Server string                     `json:"server"`
	Dir    string                     `json:"dir"`
	Base   map[string]syncproto.Entry `json:"base"`
	Local  map[string]localRec        `json:"local"`

	path string
}

func ConfigPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "simpledrive", "sync.json"), nil
}

func statePath() (string, error) {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "simpledrive", "sync-state.json"), nil
}

func LoadConfig() (*Config, error) {
	p, err := ConfigPath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errors.New("not set up yet; run `simpledrive sync init` first")
		}
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

func removeConfig() error {
	p, err := ConfigPath()
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func SaveConfig(c *Config) error {
	p, err := ConfigPath()
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(p, b, 0o600)
}

// loadState drops a state recorded for another server or folder: its base would describe neither.
func loadState(c *Config, p string) (*state, error) {
	st := &state{Server: c.Server, Dir: c.Dir, Base: map[string]syncproto.Entry{}, Local: map[string]localRec{}, path: p}
	b, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return nil, err
	}
	var saved state
	if err := json.Unmarshal(b, &saved); err != nil {
		return nil, err
	}
	if saved.Server != c.Server || saved.Dir != c.Dir {
		return st, nil
	}
	if saved.Base != nil {
		st.Base = saved.Base
	}
	if saved.Local != nil {
		st.Local = saved.Local
	}
	return st, nil
}

func (st *state) save() error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return writeAtomic(st.path, b, 0o600)
}

func writeAtomic(p string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}
