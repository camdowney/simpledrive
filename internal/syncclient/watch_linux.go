package syncclient

import (
	"bytes"
	"errors"
	"log"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"

	"simpledrive/internal/syncproto"
)

const watchMask = unix.IN_CLOSE_WRITE | unix.IN_CREATE | unix.IN_DELETE | unix.IN_MOVED_FROM |
	unix.IN_MOVED_TO | unix.IN_DELETE_SELF | unix.IN_ATTRIB

// watcher tells the loop when something in the sync folder changed, via inotify.
type watcher struct {
	fd     int
	warned bool
}

func newWatcher() (*watcher, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC)
	if err != nil {
		return nil, err
	}
	return &watcher{fd: fd}, nil
}

// add watches every folder; re-adding one already watched is a no-op, so each scan just sends all.
func (w *watcher) add(dirs []string) {
	for _, d := range dirs {
		if _, err := unix.InotifyAddWatch(w.fd, d, watchMask); err != nil {
			if errors.Is(err, unix.ENOSPC) && !w.warned {
				w.warned = true
				log.Printf("out of inotify watches; changes in some folders are only seen on the periodic " +
					"rescan. Raise fs.inotify.max_user_watches to fix")
			}
		}
	}
}

// loop signals changed for every event but those of the sync's own temp files.
func (w *watcher) loop(changed chan<- struct{}) {
	buf := make([]byte, 64<<10)
	for {
		n, err := unix.Read(w.fd, buf)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			log.Printf("watcher stopped: %v", err)
			return
		}
		relevant := false
		for off := 0; off+unix.SizeofInotifyEvent <= n; {
			ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
			name := buf[off+unix.SizeofInotifyEvent : off+unix.SizeofInotifyEvent+int(ev.Len)]
			name = bytes.TrimRight(name, "\x00")
			if !strings.HasPrefix(string(name), syncproto.TempPrefix) {
				relevant = true
			}
			off += unix.SizeofInotifyEvent + int(ev.Len)
		}
		if relevant {
			select {
			case changed <- struct{}{}:
			default:
			}
		}
	}
}
