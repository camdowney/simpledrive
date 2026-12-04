package syncclient

import (
	"log"
	"time"
)

// Event is one thing a sync did, or failed to do, for the activity feed.
type Event struct {
	Time time.Time `json:"time"`
	Op   string    `json:"op"`
	Path string    `json:"path,omitempty"`
	To   string    `json:"to,omitempty"`
	Err  string    `json:"err,omitempty"`
}

// Transfer is the file in flight right now.
type Transfer struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Done  int64  `json:"done"`
	Total int64  `json:"total"`
}

// The CLI logs what a sync does; the web UI shows it.
type reporter interface {
	event(Event)
	progress(done, total int)
	transfer(*Transfer)
}

type logReporter struct{}

func (logReporter) event(e Event) {
	msg := e.Op + " " + e.Path
	if e.To != "" {
		msg += " -> " + e.To
	}
	if e.Err != "" {
		msg += ": " + e.Err
	}
	log.Print(msg)
}

func (logReporter) progress(int, int)  {}
func (logReporter) transfer(*Transfer) {}

type progressWriter struct {
	rep reporter
	t   Transfer
}

func (w *progressWriter) Write(b []byte) (int, error) {
	w.t.Done += int64(len(b))
	t := w.t
	w.rep.transfer(&t)
	return len(b), nil
}
