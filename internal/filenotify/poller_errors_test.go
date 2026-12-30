package filenotify

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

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
