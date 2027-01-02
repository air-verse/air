// Adapted from github.com/gohugoio/hugo/watcher/filenotify (Apache-2.0): the sole hugo-internal
// call, herrors.IsNotExist, is replaced below with an equivalent local isNotExist helper so this
// file has no dependency outside the standard library and fsnotify.

package filenotify

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

var (
	// errPollerClosed is returned when the poller is closed
	errPollerClosed = errors.New("poller is closed")
	// errNoSuchWatch is returned when trying to remove a watch that doesn't exist
	errNoSuchWatch = errors.New("watch does not exist")
)

// filePoller is used to poll files for changes, especially in cases where fsnotify
// can't be run (e.g. when inotify handles are exhausted)
// filePoller satisfies the FileWatcher interface
type filePoller struct {
	// the duration between polls.
	interval time.Duration
	// watches is the list of files currently being polled; closing a watch's
	// stop channel stops it, and its exited channel is closed once the watch
	// goroutine has returned.
	watches map[string]*watchHandle
	// Will be closed when done.
	done chan struct{}
	// events is the channel to listen to for watch events
	events chan fsnotify.Event
	// errors is the channel to listen to for watch errors
	errors chan error
	// mu locks the poller for modification
	mu sync.Mutex
	// closed is used to specify when the poller has already closed
	closed bool
}

type watchHandle struct {
	stop   chan struct{}
	exited chan struct{}
}

func cleanWatchPath(name string) string {
	if name == "" {
		return ""
	}
	return filepath.Clean(name)
}

// Add adds a filename to the list of watches
// once added the file is polled for changes in a separate goroutine
func (w *filePoller) Add(name string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return errPollerClosed
	}

	name = cleanWatchPath(name)
	if _, exists := w.watches[name]; exists {
		return ErrWatchExists
	}

	item, err := newItemToWatch(name)
	if err != nil {
		return err
	}
	if item.left.FileInfo == nil {
		return os.ErrNotExist
	}

	if w.watches == nil {
		w.watches = make(map[string]*watchHandle)
	}
	handle := &watchHandle{stop: make(chan struct{}), exited: make(chan struct{})}
	w.watches[name] = handle

	go w.watch(item, handle)
	return nil
}

// Remove stops and removes watch with the specified name
func (w *filePoller) Remove(name string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.remove(name)
}

func (w *filePoller) remove(name string) error {
	if w.closed {
		return errPollerClosed
	}

	name = cleanWatchPath(name)
	handle, exists := w.watches[name]
	if !exists {
		return errNoSuchWatch
	}
	delete(w.watches, name)
	close(handle.stop)
	// Wait for the goroutine to exit so no event is sent after Remove
	// returns. Blocked sends select on stop and the goroutine never
	// takes mu, so waiting while holding mu cannot deadlock.
	<-handle.exited
	return nil
}

// Events returns the event channel
// This is used for notifications on events about watched files
func (w *filePoller) Events() <-chan fsnotify.Event {
	return w.events
}

// Errors returns the errors channel
// This is used for notifications about errors on watched files
func (w *filePoller) Errors() <-chan error {
	return w.errors
}

// Close closes the poller
// All watches are stopped, removed, and the poller cannot be added to
func (w *filePoller) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	w.closed = true
	close(w.done)
	for name, handle := range w.watches {
		close(handle.stop)
		delete(w.watches, name)
		<-handle.exited
	}

	return nil
}

// sendEvent publishes the specified event to the events channel. It gives
// up if the poller is closed or the watch is removed while blocked.
func (w *filePoller) sendEvent(e fsnotify.Event, stop <-chan struct{}) error {
	select {
	case w.events <- e:
	case <-w.done:
		return fmt.Errorf("closed")
	case <-stop:
		return fmt.Errorf("closed")
	}
	return nil
}

// sendErr publishes the specified error to the errors channel. It gives up
// if the poller is closed or the watch is removed while blocked.
func (w *filePoller) sendErr(e error, stop <-chan struct{}) error {
	select {
	case w.errors <- e:
	case <-w.done:
		return fmt.Errorf("closed")
	case <-stop:
		return fmt.Errorf("closed")
	}
	return nil
}

// watch watches item for changes until the poller is closed or the watch
// is removed.
func (w *filePoller) watch(item *itemToWatch, handle *watchHandle) {
	defer close(handle.exited)
	stop := handle.stop
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
		case <-w.done:
			return
		case <-stop:
			return
		}

		evs, err := item.checkForChanges()
		if err != nil {
			if err := w.sendErr(err, stop); err != nil {
				return
			}
			// Keep the last valid snapshot so a transient poll error does not
			// wipe item.left and emit spurious Create events once it clears.
			continue
		}

		item.left, item.right = item.right, item.left

		for _, ev := range evs {
			if err := w.sendEvent(ev, stop); err != nil {
				return
			}
		}

	}
}

// recording records the state of a file or a dir.
type recording struct {
	os.FileInfo

	// Set if FileInfo is a dir.
	entries map[string]os.FileInfo
}

func (r *recording) clear() {
	r.FileInfo = nil
	if r.entries != nil {
		for k := range r.entries {
			delete(r.entries, k)
		}
	}
}

func (r *recording) record(filename string) error {
	r.clear()

	fi, err := os.Stat(filename)
	if err != nil && !isNotExist(err) {
		return err
	}

	if fi == nil {
		return nil
	}

	r.FileInfo = fi

	// If fi is a dir, we watch the files inside that directory (not recursively).
	// This matches the behavior of fsnotity.
	if fi.IsDir() {
		fis, err := readDir(filename)
		// The dir may have been removed since Stat.
		if err != nil {
			if isNotExist(err) {
				r.clear()
				return nil
			}
			return err
		}

		for _, fi := range fis {
			r.entries[fi.Name()] = fi
		}
	}

	return nil
}

var readDir = readDirOS

func readDirOS(name string) ([]os.FileInfo, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdir(-1)
}

// itemToWatch may be a file or a dir.
type itemToWatch struct {
	// Full path to the filename.
	filename string

	// Snapshots of the stat state of this file or dir.
	left  *recording
	right *recording
}

func newItemToWatch(filename string) (*itemToWatch, error) {
	r := &recording{
		entries: make(map[string]os.FileInfo),
	}
	err := r.record(filename)
	if err != nil {
		return nil, err
	}

	return &itemToWatch{filename: filename, left: r}, nil
}

func (item *itemToWatch) checkForChanges() ([]fsnotify.Event, error) {
	if item.right == nil {
		item.right = &recording{
			entries: make(map[string]os.FileInfo),
		}
	}

	err := item.right.record(item.filename)
	if err != nil && !isNotExist(err) {
		return nil, err
	}

	dirOp := checkChange(item.left.FileInfo, item.right.FileInfo)

	if dirOp != 0 {
		evs := []fsnotify.Event{{Op: dirOp, Name: item.filename}}
		return evs, nil
	}

	if item.left.FileInfo == nil || !item.left.IsDir() {
		// Done.
		return nil, nil
	}

	left, right := item.left.entries, item.right.entries
	var evs []fsnotify.Event

	for name, fi := range left {
		if op := checkChange(fi, right[name]); op != 0 {
			evs = append(evs, fsnotify.Event{Op: op, Name: filepath.Join(item.filename, name)})
		}
	}
	for name := range right {
		if _, exists := left[name]; !exists {
			evs = append(evs, fsnotify.Event{Op: fsnotify.Create, Name: filepath.Join(item.filename, name)})
		}
	}

	return evs, nil
}

func checkChange(fi1, fi2 os.FileInfo) fsnotify.Op {
	if fi1 == nil && fi2 != nil {
		return fsnotify.Create
	}
	if fi1 != nil && fi2 == nil {
		return fsnotify.Remove
	}
	if fi1 == nil && fi2 == nil {
		return 0
	}
	if fi1.IsDir() || fi2.IsDir() {
		return 0
	}
	written := fi1.ModTime() != fi2.ModTime() || fi1.Size() != fi2.Size()
	// One poll can cover both kinds of change. Report the write: Air ignores Chmod events.
	// Only for regular files: after a Write event Air may read the file, and a named pipe would block.
	if written && fi1.Mode().IsRegular() && fi2.Mode().IsRegular() {
		return fsnotify.Write
	}
	if fi1.Mode() != fi2.Mode() {
		return fsnotify.Chmod
	}
	if written {
		return fsnotify.Write
	}

	return 0
}

// isNotExist reports whether err indicates a "file does not exist" condition,
// unwrapping err first since os.IsNotExist does not consider wrapped errors.
func isNotExist(err error) bool {
	if os.IsNotExist(err) {
		return true
	}
	return os.IsNotExist(errors.Unwrap(err))
}
