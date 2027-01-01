//go:build linux || darwin

package filenotify

import (
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The limit applies to the whole process, so this test must not call t.Parallel().
func TestNewEventWatcherFDLimit(t *testing.T) {
	// The runtime aborts if it cannot open its network poller, so make sure it is open already.
	r, w, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.NoError(t, w.Close())

	var old syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(syscall.RLIMIT_NOFILE, &old))
	lowered := old
	lowered.Cur = 0
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lowered))
	watcher, err := NewEventWatcher()
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &old))

	require.ErrorIs(t, err, syscall.EMFILE)
	assert.Nil(t, watcher)
}
