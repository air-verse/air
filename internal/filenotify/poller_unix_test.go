//go:build !windows

package filenotify

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/require"
)

func TestPollerNamedPipeWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pipe := filepath.Join(t.TempDir(), "pipe")
		require.NoError(t, syscall.Mkfifo(pipe, 0o600))
		w := NewPollingWatcher(time.Second)
		defer w.Close()
		require.NoError(t, w.Add(pipe))

		// Writing to a pipe updates its modification time but not its mode.
		modTime := time.Now().Add(-time.Hour)
		require.NoError(t, os.Chtimes(pipe, modTime, modTime))
		select {
		case ev := <-w.Events():
			require.Equal(t, fsnotify.Event{Name: pipe, Op: fsnotify.Write}, ev)
		case err := <-w.Errors():
			t.Fatal(err)
		case <-time.After(2 * time.Second):
			t.Fatal("missing write event")
		}
	})
}
