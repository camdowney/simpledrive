//go:build !linux

package syncclient

import "errors"

type watcher struct{}

func newWatcher() (*watcher, error) {
	return nil, errors.New("live watching needs Linux; relying on the periodic rescan")
}

func (w *watcher) add(dirs []string) {}

func (w *watcher) loop(changed chan<- struct{}) {}
