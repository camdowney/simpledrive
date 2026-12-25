package syncclient

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"
)

// setup logs a device in and saves its config; both the CLI and the web UI come through here.
func setup(ctx context.Context, server, username, password, code, device, dir string) (*Config, error) {
	server = strings.TrimRight(strings.TrimSpace(server), "/")
	if server != "" && !strings.Contains(server, "://") {
		server = "https://" + server
	}
	u, err := url.Parse(server)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, errors.New("the server address should look like https://drive.example.com")
	}
	abs, err := expandDir(dir)
	if err != nil {
		return nil, err
	}
	if device == "" {
		device, _ = os.Hostname()
	}
	device = strings.NewReplacer("/", "-", "\\", "-").Replace(strings.TrimSpace(device))
	if device == "" {
		return nil, errors.New("give this device a name")
	}
	if strings.TrimSpace(username) == "" || password == "" {
		return nil, errors.New("enter your username and password")
	}

	token, err := newAPI(server, "").login(ctx, strings.TrimSpace(username), password, code, device)
	if err != nil {
		return nil, fmt.Errorf("couldn't sign in: %w", err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, err
	}
	cfg := &Config{Server: server, Device: device, Token: token, Dir: abs}
	if err := SaveConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// expandDir refuses the home folder and the root: syncing either would upload far more than meant.
func expandDir(dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	home, _ := os.UserHomeDir()
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		dir = filepath.Join(home, strings.TrimPrefix(dir, "~"))
	}
	if !filepath.IsAbs(dir) {
		return "", errors.New("choose a folder, like ~/Drive")
	}
	dir = filepath.Clean(dir)
	if dir == "/" || dir == home {
		return "", errors.New("choose a folder of its own, like ~/Drive, not your whole home folder")
	}
	return dir, nil
}

// Init is the terminal version of the web UI's setup form.
func Init(ctx context.Context, server, dir, device, username string) error {
	in := bufio.NewReader(os.Stdin)
	if username == "" {
		fmt.Print("Username: ")
		line, err := in.ReadString('\n')
		if err != nil {
			return err
		}
		username = strings.TrimSpace(line)
	}
	password, err := readPassword(in)
	if err != nil {
		return err
	}
	cfg, err := setup(ctx, server, username, password, "", device, dir)
	if errors.As(err, new(codeError)) {
		fmt.Print("Authenticator code: ")
		code, rerr := in.ReadString('\n')
		if rerr != nil && code == "" {
			return rerr
		}
		cfg, err = setup(ctx, server, username, password, strings.TrimSpace(code), device, dir)
	}
	if err != nil {
		return err
	}
	p, _ := ConfigPath()
	fmt.Printf("Device %q is set up to sync %s. Config saved to %s\n", cfg.Device, cfg.Dir, p)
	return nil
}

// readPassword prompts without echo on a terminal, and reads a plain line from a pipe.
func readPassword(in *bufio.Reader) (string, error) {
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		fmt.Print("Password: ")
		b, err := term.ReadPassword(fd)
		fmt.Println()
		return string(b), err
	}
	line, err := in.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func RunOnce(ctx context.Context) error {
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	sp, err := statePath()
	if err != nil {
		return err
	}
	s, err := newSyncer(cfg, sp)
	if err != nil {
		return err
	}
	return s.settle(ctx)
}

// debounce waits for a burst of local changes, a copy of many files say, to go quiet.
func debounce(ctx context.Context, ch <-chan struct{}) {
	quiet := time.NewTimer(time.Second)
	defer quiet.Stop()
	limit := time.After(10 * time.Second)
	for {
		select {
		case <-ch:
			quiet.Reset(time.Second)
		case <-quiet.C:
			return
		case <-limit:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (s *syncer) watchRemote(ctx context.Context, changed chan<- struct{}) {
	var gen uint64
	have := false
	var backoff time.Duration
	for ctx.Err() == nil {
		g, err := s.api.wait(ctx, gen, have)
		if err != nil {
			backoff = min(max(backoff*2, 5*time.Second), 2*time.Minute)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
			}
			continue
		}
		backoff = 0
		if have && g != gen {
			select {
			case changed <- struct{}{}:
			default:
			}
		}
		gen, have = g, true
	}
}
