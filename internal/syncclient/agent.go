package syncclient

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"simpledrive/internal/syncproto"
)

const maxEvents = 200

// Status is everything the web UI shows, in one poll.
type Status struct {
	State      string     `json:"state"` // setup, starting, idle, syncing, paused, error
	Server     string     `json:"server,omitempty"`
	Device     string     `json:"device,omitempty"`
	Dir        string     `json:"dir,omitempty"`
	LastSync   *time.Time `json:"lastSync,omitempty"`
	Error      string     `json:"error,omitempty"`
	NeedsLogin bool       `json:"needsLogin,omitempty"`
	RetryAt    *time.Time `json:"retryAt,omitempty"`
	OpsDone    int        `json:"opsDone"`
	OpsTotal   int        `json:"opsTotal"`
	Transfer   *Transfer  `json:"transfer,omitempty"`
	Events     []Event    `json:"events"`
	Autostart  bool       `json:"autostart"`
	CanPick    bool       `json:"canPick"`
	Hostname   string     `json:"hostname"`
	Version    string     `json:"version"`
	UpdateNote string     `json:"updateNote,omitempty"`
	// Update is a version waiting for a yes.
	Update     *syncproto.BinaryInfo `json:"update,omitempty"`
	Installing bool                  `json:"installing,omitempty"`
}

// Agent runs the sync in the background and lets the web UI start, stop and watch it.
type Agent struct {
	interval   time.Duration
	local      chan struct{}
	kick       chan struct{}
	updateKick chan struct{}
	install    chan string
	w          *watcher

	mu         sync.Mutex
	cfg        *Config
	lastSync   time.Time
	errMsg     string
	needsLogin bool
	retryAt    time.Time
	opsDone    int
	opsTotal   int
	inFlight   *Transfer
	events     []Event
	updateNote string
	update     *syncproto.BinaryInfo
	installing bool
	cancel     context.CancelFunc
	done       chan struct{}
}

func NewAgent(interval time.Duration) *Agent {
	a := &Agent{interval: interval, local: make(chan struct{}, 1), kick: make(chan struct{}, 1),
		updateKick: make(chan struct{}, 1), install: make(chan string, 1)}
	if cfg, err := LoadConfig(); err == nil {
		a.cfg = cfg
	}
	// One watcher for the life of the process: an inotify read can't be interrupted to close it.
	if w, err := newWatcher(); err != nil {
		log.Print(err)
	} else {
		a.w = w
		go w.loop(a.local)
	}
	return a
}

func (a *Agent) Configured() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg != nil
}

func (a *Agent) start() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cfg == nil || a.cfg.Paused || a.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel, a.done = cancel, make(chan struct{})
	go a.loop(ctx, *a.cfg, a.done)
}

func (a *Agent) stop() {
	a.mu.Lock()
	cancel, done := a.cancel, a.done
	a.cancel, a.done = nil, nil
	a.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	a.mu.Lock()
	a.opsDone, a.opsTotal, a.inFlight = 0, 0, nil
	a.mu.Unlock()
}

func (a *Agent) loop(ctx context.Context, cfg Config, done chan struct{}) {
	defer close(done)
	sp, err := statePath()
	if err != nil {
		a.fail(err, time.Time{})
		return
	}
	s, err := newSyncer(&cfg, sp)
	if err != nil {
		a.fail(err, time.Time{})
		return
	}
	s.rep = a
	remote := make(chan struct{}, 1)
	go s.watchRemote(ctx, remote)
	log.Printf("syncing %s with %s as %q", cfg.Dir, cfg.Server, cfg.Device)

	var backoff time.Duration
	for {
		err := a.settleSafely(ctx, s)
		if ctx.Err() != nil {
			return
		}
		wait := a.interval
		switch {
		case errors.Is(err, errUnauthorized):
			wait = time.Hour
			a.fail(err, time.Time{})
		case err != nil:
			backoff = min(max(backoff*2, 15*time.Second), 5*time.Minute)
			wait = backoff
			a.fail(err, time.Now().Add(wait))
			log.Printf("sync failed, retrying in %s: %v", wait, err)
			// Often the server has moved to a release this copy can't talk to.
			select {
			case a.updateKick <- struct{}{}:
			default:
			}
		default:
			backoff = 0
			a.succeeded()
			if s.settling {
				// No further event may come for a file that has simply finished being written.
				wait = settleTime + time.Second
			}
		}
		if a.w != nil {
			a.w.add(s.dirs)
		}
		select {
		case <-ctx.Done():
			return
		case <-a.local:
			debounce(ctx, a.local)
		case <-remote:
		case <-a.kick:
		case <-time.After(wait):
		}
	}
}

// A bug hit by one file shows on the page and is retried, rather than ending the whole process.
func (a *Agent) settleSafely(ctx context.Context, s *syncer) (err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("sync pass panicked: %v\n%s", r, debug.Stack())
			err = fmt.Errorf("internal error: %v", r)
		}
	}()
	return s.settle(ctx)
}

func (a *Agent) fail(err error, retryAt time.Time) {
	a.mu.Lock()
	a.errMsg, a.retryAt = err.Error(), retryAt
	a.needsLogin = errors.Is(err, errUnauthorized)
	a.mu.Unlock()
}

func (a *Agent) succeeded() {
	a.mu.Lock()
	a.lastSync, a.errMsg, a.needsLogin, a.retryAt = time.Now(), "", false, time.Time{}
	a.mu.Unlock()
}

func (a *Agent) event(e Event) {
	e.Time = time.Now()
	logReporter{}.event(e)
	a.mu.Lock()
	a.events = append(a.events, e)
	if len(a.events) > maxEvents {
		a.events = a.events[len(a.events)-maxEvents:]
	}
	a.mu.Unlock()
}

func (a *Agent) progress(done, total int) {
	a.mu.Lock()
	a.opsDone, a.opsTotal = done, total
	a.mu.Unlock()
}

func (a *Agent) transfer(t *Transfer) {
	a.mu.Lock()
	a.inFlight = t
	a.mu.Unlock()
}

func (a *Agent) Status() Status {
	host, _ := os.Hostname()
	_, pickErr := exec.LookPath("zenity")
	st := Status{Autostart: autostartEnabled(), CanPick: pickErr == nil, Hostname: host,
		Version: syncproto.BuildVersion()}

	a.mu.Lock()
	defer a.mu.Unlock()
	st.UpdateNote, st.Update, st.Installing = a.updateNote, a.update, a.installing
	st.Events = append([]Event{}, a.events...) // nil would reach the page as null
	slices.Reverse(st.Events)
	if a.cfg == nil {
		st.State = "setup"
		return st
	}
	st.Server, st.Device, st.Dir = a.cfg.Server, a.cfg.Device, a.cfg.Dir
	st.Error, st.NeedsLogin = a.errMsg, a.needsLogin
	st.OpsDone, st.OpsTotal = a.opsDone, a.opsTotal
	if a.inFlight != nil {
		t := *a.inFlight
		st.Transfer = &t
	}
	if !a.lastSync.IsZero() {
		t := a.lastSync
		st.LastSync = &t
	}
	if !a.retryAt.IsZero() {
		t := a.retryAt
		st.RetryAt = &t
	}
	switch {
	case a.cfg.Paused:
		st.State = "paused"
	case a.opsTotal > 0:
		st.State = "syncing"
	case a.errMsg != "":
		st.State = "error"
	case a.lastSync.IsZero():
		st.State = "starting"
	default:
		st.State = "idle"
	}
	return st
}

func (a *Agent) Setup(ctx context.Context, server, username, password, code, device, dir string) error {
	cfg, err := setup(ctx, server, username, password, code, device, dir)
	if err != nil {
		return err
	}
	a.stop()
	a.mu.Lock()
	a.cfg = cfg
	a.events, a.lastSync, a.errMsg, a.needsLogin = nil, time.Time{}, "", false
	a.mu.Unlock()
	a.start()
	return nil
}

func (a *Agent) SetPaused(paused bool) error {
	a.mu.Lock()
	if a.cfg == nil {
		a.mu.Unlock()
		return errors.New("not set up")
	}
	cfg := *a.cfg
	cfg.Paused = paused
	if err := SaveConfig(&cfg); err != nil {
		a.mu.Unlock()
		return err
	}
	a.cfg = &cfg
	a.mu.Unlock()
	if paused {
		a.stop()
	} else {
		a.start()
	}
	return nil
}

func (a *Agent) SyncNow() {
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

// Files and sync state stay, so signing back in to the same folder picks up where it left off.
func (a *Agent) SignOut(ctx context.Context) error {
	a.stop()
	a.mu.Lock()
	cfg := a.cfg
	a.mu.Unlock()
	if cfg != nil {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := newAPI(cfg.Server, cfg.Token).logout(ctx); err != nil {
			log.Printf("signing out on the server: %v", err)
		}
		cancel()
	}
	if err := removeConfig(); err != nil {
		return err
	}
	setAutostart(false)
	a.mu.Lock()
	a.cfg, a.events, a.lastSync, a.errMsg, a.needsLogin = nil, nil, time.Time{}, "", false
	a.mu.Unlock()
	return nil
}

// dir is the synced folder, for opening things in it.
func (a *Agent) dir() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cfg == nil {
		return ""
	}
	return a.cfg.Dir
}

func (a *Agent) server() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cfg == nil {
		return ""
	}
	return a.cfg.Server
}
