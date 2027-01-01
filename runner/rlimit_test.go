//go:build linux || darwin

package runner

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withRlimit runs f with the soft limit of resource lowered to limit. The limit applies to the
// whole process, so tests using it must not call t.Parallel().
func withRlimit(t *testing.T, resource int, limit uint64, f func()) {
	t.Helper()
	// The runtime aborts if it cannot open its network poller, so make sure it is open already.
	r, w, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.NoError(t, w.Close())

	var old syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(resource, &old))
	lowered := old
	lowered.Cur = limit
	require.NoError(t, syscall.Setrlimit(resource, &lowered))
	defer func() { require.NoError(t, syscall.Setrlimit(resource, &old)) }()
	f()
}

// startPIDBin runs a bin that appends its PID to a file and sleeps. It returns the bin's PID and
// a func that counts how often the bin has started.
func startPIDBin(t *testing.T, e *Engine) (pid int, starts func() int) {
	t.Helper()
	path := filepath.Join(e.config.Root, "pids")
	e.config.Build.Entrypoint = entrypoint{}
	e.config.Build.Bin = fmt.Sprintf(`sh -c 'echo $$ >> "%s"; exec sleep 60'`, path)
	pids := func() []string {
		data, _ := os.ReadFile(path)
		return strings.Fields(string(data))
	}
	t.Cleanup(e.stopBin)
	require.NoError(t, e.runBin())
	require.NoError(t, waitForCondition(t, 5*time.Second, func() bool { return len(pids()) == 1 }, "bin to start"))
	pid, err := strconv.Atoi(pids()[0])
	require.NoError(t, err)
	return pid, func() int { return len(pids()) }
}

func TestNewEngineFDLimit(t *testing.T) {
	cfg := defaultConfig()
	withRlimit(t, syscall.RLIMIT_NOFILE, 0, func() {
		e, err := NewEngineWithConfig(&cfg, false)
		require.ErrorIs(t, err, syscall.EMFILE)
		assert.Nil(t, e)
	})
}

// A directory that cannot be listed is skipped, and a later scan still caches its files.
func TestCacheFileChecksumsFDLimit(t *testing.T) {
	e := newFailureTestEngine(t)
	path := filepath.Join(e.config.Root, "main.go")
	writeFile(t, path, "package main\n")

	withRlimit(t, syscall.RLIMIT_NOFILE, 0, func() {
		require.NoError(t, e.cacheFileChecksums(e.config.Root, &sync.Map{}))
	})
	assert.NotContains(t, e.fileChecksums.m, path)

	require.NoError(t, e.cacheFileChecksums(e.config.Root, &sync.Map{}))
	assert.Contains(t, e.fileChecksums.m, path)
}

// On Linux the descendants cannot be read from /proc then, but the bin must still be killed.
func TestStopBinFDLimit(t *testing.T) {
	e := newFailureTestEngine(t)
	pid, _ := startPIDBin(t, e)

	withRlimit(t, syscall.RLIMIT_NOFILE, 0, e.stopBin)

	require.NoError(t, waitForCondition(t, 5*time.Second, func() bool {
		return syscall.Kill(pid, 0) != nil
	}, "bin to exit"))
}

func TestCancelCommandFDLimit(t *testing.T) {
	e := newFailureTestEngine(t)
	started := filepath.Join(e.config.Root, "started")
	stopCh := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- e.runCommand(fmt.Sprintf(`touch "%s"; exec sleep 60`, started), stopCh) }()
	require.NoError(t, waitForCondition(t, 5*time.Second, func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, "command to start"))

	withRlimit(t, syscall.RLIMIT_NOFILE, 0, func() {
		close(stopCh)
		select {
		case err := <-done:
			require.Error(t, err)
		case <-time.After(10 * time.Second):
			t.Error("canceled command did not exit")
		}
	})
}

// A rerun that cannot start the bin is logged and ends the rerun loop.
func TestRerunFDLimit(t *testing.T) {
	e := newFailureTestEngine(t)
	e.config.Build.Rerun = true
	e.config.Build.RerunDelay = 1
	failed := make(chan string, 1)
	e.logger.loggers["main"] = func(format string, args ...any) {
		if msg := fmt.Sprintf(format, args...); strings.HasPrefix(msg, "failed to start") {
			failed <- msg
		}
	}
	pid, starts := startPIDBin(t, e)

	withRlimit(t, syscall.RLIMIT_NOFILE, 0, func() {
		require.NoError(t, syscall.Kill(pid, syscall.SIGKILL))
		select {
		case msg := <-failed:
			assert.Contains(t, msg, syscall.EMFILE.Error())
		case <-time.After(10 * time.Second):
			t.Error("rerun did not report the failed start")
		}
	})

	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, 1, starts())
}

// The limit would also hit the test log that go test writes, so this runs in a child process.
func TestWriteDefaultConfigFileSizeLimit(t *testing.T) {
	if os.Getenv("AIR_TEST_FSIZE") == "1" {
		t.Chdir(t.TempDir())
		withRlimit(t, syscall.RLIMIT_FSIZE, 0, func() {
			_, err := writeDefaultConfig()
			require.ErrorIs(t, err, syscall.EFBIG)
			require.ErrorContains(t, err, "failed to write to "+dftTOML)
		})
		return
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$",
		// Keep the child's coverage in the parent's profile.
		"-test.gocoverdir="+flag.Lookup("test.gocoverdir").Value.String())
	cmd.Env = append(os.Environ(), "AIR_TEST_FSIZE=1")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
}
