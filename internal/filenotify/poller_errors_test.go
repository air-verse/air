package filenotify

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/require"
)

func TestPollerDuplicateWatch(t *testing.T) {
	dir := t.TempDir()
	w := NewPollingWatcher(watchWaitTime)
	defer w.Close()

	require.NoError(t, w.Add(dir))
	require.ErrorIs(t, w.Add(dir), ErrWatchExists)
	require.NoError(t, w.Remove(dir))
	require.ErrorIs(t, w.Remove(dir), errNoSuchWatch)
	require.NoError(t, w.Close())
	require.ErrorIs(t, w.Remove(dir), errPollerClosed)
}

func TestPollerCloseWithUnreadEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		w := NewPollingWatcher(time.Second)
		require.NoError(t, w.Add(dir))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "new"), nil, 0o600))

		// Advance the fake clock until the watch is blocked sending Create.
		time.Sleep(2 * time.Second)
		require.NoError(t, w.Close())
		select {
		case ev := <-w.Events():
			t.Fatalf("event after close: %v", ev)
		default:
		}
	})
}

func TestPollerStatError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a missing path when a parent is a regular file")
	}

	for _, action := range []string{"remove", "close"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "dir")
				path := filepath.Join(dir, "file")
				require.NoError(t, os.Mkdir(dir, 0o700))
				require.NoError(t, os.WriteFile(path, nil, 0o600))
				w := NewPollingWatcher(time.Second)
				defer w.Close()
				require.NoError(t, w.Add(path))

				// A non-directory parent makes Stat fail even when running as root.
				require.NoError(t, os.RemoveAll(dir))
				require.NoError(t, os.WriteFile(dir, nil, 0o600))
				select {
				case err := <-w.Errors():
					require.ErrorIs(t, err, syscall.ENOTDIR)
				case ev := <-w.Events():
					t.Fatalf("expected a stat error, got %v", ev)
				case <-time.After(2 * time.Second):
					t.Fatal("missing stat error")
				}

				// Leave the next error unread. Stopping the watch must still return.
				time.Sleep(2 * time.Second)
				if action == "remove" {
					require.NoError(t, w.Remove(path))
					require.ErrorIs(t, w.Add(path), syscall.ENOTDIR)
				} else {
					require.NoError(t, w.Close())
				}
			})
		})
	}
}

func TestPollerUnreadableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod does not control directory read access on Windows")
	}

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o100))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })
	if f, err := os.Open(dir); err == nil {
		f.Close()
		t.Skip("process can read directories without read permission")
	}

	w := NewPollingWatcher(watchWaitTime)
	defer w.Close()
	require.ErrorIs(t, w.Add(dir), os.ErrPermission)
	require.NoError(t, os.Chmod(dir, 0o700))
	require.NoError(t, w.Add(dir), "a failed snapshot must not register a watch")
}

func TestPollerErrorPreservesSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "main.go")
		require.NoError(t, os.WriteFile(file, []byte("package main\n"), 0o600))

		item, err := newItemToWatch(dir)
		require.NoError(t, err)
		require.NotNil(t, item.left.FileInfo)
		require.Contains(t, item.left.entries, "main.go")

		// Trigger a non-NotExist stat error (EINVAL on every OS) on the next poll
		// without mutating item concurrently with the watch goroutine.
		item.filename = filepath.Join(dir, "invalid\x00path")

		w, ok := NewPollingWatcher(time.Second).(*filePoller)
		require.True(t, ok)
		handle := &watchHandle{stop: make(chan struct{}), exited: make(chan struct{})}
		go w.watch(item, handle)

		select {
		case err := <-w.Errors():
			require.Error(t, err)
		case ev := <-w.Events():
			t.Fatalf("expected a stat error, got %v", ev)
		case <-time.After(2 * time.Second):
			t.Fatal("missing stat error")
		}

		close(handle.stop)
		<-handle.exited

		// The failed poll must not replace item.left with the cleared snapshot.
		require.NotNil(t, item.left.FileInfo)
		require.Contains(t, item.left.entries, "main.go")

		// Once the transient error clears, polling the unchanged directory must
		// report no spurious Create events.
		item.filename = dir
		evs, err := item.checkForChanges()
		require.NoError(t, err)
		require.Empty(t, evs)
	})
}

func TestPollerTransientReadDirErrorEmitsNoSpuriousEvents(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod does not control directory read access on Windows")
	}

	dir := t.TempDir()
	file := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(file, []byte("package main\n"), 0o600))

	require.NoError(t, os.Chmod(dir, 0o100))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })
	if f, err := os.Open(dir); err == nil {
		f.Close()
		t.Skip("process can read directories without read permission")
	}
	require.NoError(t, os.Chmod(dir, 0o700))

	synctest.Test(t, func(t *testing.T) {
		w := NewPollingWatcher(time.Second)
		defer w.Close()
		require.NoError(t, w.Add(dir))

		// Make directory listing fail for one poll tick.
		require.NoError(t, os.Chmod(dir, 0o100))
		select {
		case err := <-w.Errors():
			require.ErrorIs(t, err, os.ErrPermission)
		case ev := <-w.Events():
			t.Fatalf("expected permission error, got %v", ev)
		case <-time.After(2 * time.Second):
			t.Fatal("missing permission error")
		}

		// Restore read permission without modifying any file. The next poll
		// must compare against the last valid snapshot and emit no events.
		require.NoError(t, os.Chmod(dir, 0o700))
		select {
		case ev := <-w.Events():
			t.Fatalf("unexpected event after transient poll error: %v", ev)
		case err := <-w.Errors():
			t.Fatalf("unexpected error after restoring permissions: %v", err)
		case <-time.After(2 * time.Second):
		}
	})
}

func TestPollerCheckForChangesDirRemovedBeforeReadDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "watched")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o600))

	item, err := newItemToWatch(dir)
	require.NoError(t, err)

	origReadDir := readDir
	t.Cleanup(func() { readDir = origReadDir })
	removed := false
	readDir = func(name string) ([]os.FileInfo, error) {
		if !removed && name == dir {
			removed = true
			if err := os.RemoveAll(dir); err != nil {
				return nil, err
			}
		}
		return origReadDir(name)
	}

	evs, err := item.checkForChanges()
	require.NoError(t, err)
	require.Nil(t, item.right.FileInfo)
	require.Empty(t, item.right.entries)
	require.Equal(t, []fsnotify.Event{{Op: fsnotify.Remove, Name: dir}}, evs)
}

func TestPollerAddDirRemovedBeforeReadDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "watched")
	require.NoError(t, os.Mkdir(dir, 0o700))

	origReadDir := readDir
	t.Cleanup(func() { readDir = origReadDir })
	removed := false
	readDir = func(name string) ([]os.FileInfo, error) {
		if !removed && name == dir {
			removed = true
			if err := os.RemoveAll(dir); err != nil {
				return nil, err
			}
		}
		return origReadDir(name)
	}

	w := NewPollingWatcher(watchWaitTime)
	defer w.Close()

	require.ErrorIs(t, w.Add(dir), os.ErrNotExist)
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, w.Add(dir), "a directory removed before readDir must not register a watch")
}

func TestPollerAddReadDirNonNotExistError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "watched")
	require.NoError(t, os.Mkdir(dir, 0o700))

	origReadDir := readDir
	t.Cleanup(func() { readDir = origReadDir })
	readDir = func(string) ([]os.FileInfo, error) {
		return nil, os.ErrPermission
	}

	w := NewPollingWatcher(watchWaitTime)
	defer w.Close()
	require.ErrorIs(t, w.Add(dir), os.ErrPermission)
}

func TestPollerAddDuplicateSkipsSnapshot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "watched")
	require.NoError(t, os.Mkdir(dir, 0o700))

	origReadDir := readDir
	t.Cleanup(func() { readDir = origReadDir })
	readDirCalls := 0
	readDir = func(name string) ([]os.FileInfo, error) {
		if name == dir {
			readDirCalls++
		}
		return origReadDir(name)
	}

	w := NewPollingWatcher(time.Hour)
	defer w.Close()

	require.NoError(t, w.Add(dir))
	require.Equal(t, 1, readDirCalls)

	// Re-adding an already-watched path must return ErrWatchExists without
	// re-reading the directory under the poller mutex.
	require.ErrorIs(t, w.Add(dir), ErrWatchExists)
	require.Equal(t, 1, readDirCalls)

	// Even if the directory disappears while still watched, Add must still
	// report ErrWatchExists until the watch is removed.
	require.NoError(t, os.RemoveAll(dir))
	require.ErrorIs(t, w.Add(dir), ErrWatchExists)
	require.Equal(t, 1, readDirCalls)

	require.NoError(t, w.Remove(dir))
	require.ErrorIs(t, w.Add(dir), os.ErrNotExist)
}

func TestPollerNormalizesWatchPaths(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "watched")
	require.NoError(t, os.Mkdir(dir, 0o700))

	trailing := dir + string(os.PathSeparator)
	dotted := dir + string(os.PathSeparator) + "."

	w := NewPollingWatcher(time.Hour)
	defer w.Close()

	// Uncleaned paths must deduplicate against the cleaned path and be
	// removable via either spelling, matching fsnotify's filepath.Clean behavior.
	require.NoError(t, w.Add(trailing))
	require.ErrorIs(t, w.Add(dir), ErrWatchExists)
	require.ErrorIs(t, w.Add(dotted), ErrWatchExists)
	require.NoError(t, w.Remove(dir))

	// Removing with an uncleaned spelling must also stop the cleaned watch.
	require.NoError(t, w.Add(dir))
	require.NoError(t, w.Remove(dotted))
	require.ErrorIs(t, w.Remove(dir), errNoSuchWatch)

	// An empty path must never be cleaned to ".", which would watch or remove CWD.
	require.ErrorIs(t, w.Add(""), os.ErrNotExist)
	require.NoError(t, w.Add("."))
	require.ErrorIs(t, w.Remove(""), errNoSuchWatch)
	require.NoError(t, w.Remove("."))

	// Events for a path added with an uncleaned spelling must report the cleaned path.
	synctest.Test(t, func(t *testing.T) {
		watched := filepath.Join(t.TempDir(), "watched")
		require.NoError(t, os.Mkdir(watched, 0o700))

		pw := NewPollingWatcher(time.Second)
		defer pw.Close()
		require.NoError(t, pw.Add(watched+string(os.PathSeparator)))
		require.NoError(t, os.RemoveAll(watched))

		select {
		case ev := <-pw.Events():
			require.Equal(t, fsnotify.Event{Name: watched, Op: fsnotify.Remove}, ev)
		case err := <-pw.Errors():
			t.Fatalf("unexpected error: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("missing remove event")
		}
	})
}

func TestPollerIsNotExistUnwrapsErrorChains(t *testing.T) {
	_, statErr := os.Stat(filepath.Join(t.TempDir(), "does-not-exist"))
	require.Error(t, statErr)

	require.False(t, isNotExist(nil))
	require.False(t, isNotExist(os.ErrPermission))
	require.True(t, isNotExist(os.ErrNotExist))
	require.True(t, isNotExist(statErr))
	require.True(t, isNotExist(fmt.Errorf("layer1: %w", os.ErrNotExist)))
	require.True(t, isNotExist(fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", statErr))))
	require.True(t, isNotExist(errors.Join(errors.New("context"), os.ErrNotExist)))
}

func TestPollerCheckForChangesWrappedNotExistReadDirError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "watched")
	require.NoError(t, os.Mkdir(dir, 0o700))

	item, err := newItemToWatch(dir)
	require.NoError(t, err)

	origReadDir := readDir
	t.Cleanup(func() { readDir = origReadDir })
	readDir = func(string) ([]os.FileInfo, error) {
		return nil, fmt.Errorf("read dir: %w", fmt.Errorf("open: %w", os.ErrNotExist))
	}

	evs, err := item.checkForChanges()
	require.NoError(t, err)
	require.Nil(t, item.right.FileInfo)
	require.Empty(t, item.right.entries)
	require.Equal(t, []fsnotify.Event{{Op: fsnotify.Remove, Name: dir}}, evs)
}
