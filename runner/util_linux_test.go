package runner

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func Test_sendSignalToProcessTree_ConcurrentSignalSending(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires /proc")
	}

	_, b, _, _ := runtime.Caller(0)
	dir := filepath.Dir(b)
	err := os.Chdir(dir)
	if err != nil {
		t.Fatalf("couldn't change directory: %v", err)
	}

	_ = os.Remove("pid")
	defer os.Remove("pid")

	e := Engine{
		config: &Config{
			Build: cfgBuild{
				SendInterrupt: false,
			},
		},
	}

	// Start a process tree with multiple children
	startChan := make(chan *exec.Cmd)
	go func() {
		cmd, _, _, err := e.startCmd("sh _testdata/run-many-processes.sh")
		if err != nil {
			t.Errorf("failed to start command: %v", err)
			return
		}
		startChan <- cmd
		if err := cmd.Wait(); err != nil {
			t.Logf("wait returned: %v", err)
		}
	}()

	cmd := <-startChan
	pid := cmd.Process.Pid
	time.Sleep(2 * time.Second)

	// Send signal using the concurrent implementation
	err = sendSignalToProcessTree(pid, syscall.SIGKILL)

	// Should not return an error for successful kill
	if err != nil && !errors.Is(err, syscall.ESRCH) {
		t.Errorf("unexpected error from sendSignalToProcessTree: %v", err)
	}

	// Verify all processes were killed
	bytesRead, err := os.ReadFile("pid")
	require.NoError(t, err)
	lines := strings.Split(string(bytesRead), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if _, err := strconv.Atoi(line); err != nil {
			t.Logf("failed to convert str to int %v", err)
			continue
		}
		_, err = exec.Command("ps", "-p", line, "-o", "comm= ").Output()
		if err == nil {
			t.Fatalf("process should be killed %v", line)
		}
	}
}

// Test_readChildPIDs_NonMainThread tests that a child forked by a non-main thread is found. dlv
// starts the debugged program that way, in its own process group, so missing it leaves an orphan.
func Test_readChildPIDs_NonMainThread(t *testing.T) {
	started := make(chan *exec.Cmd)
	var startLocked func()
	startLocked = func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if syscall.Gettid() == os.Getpid() {
			// This goroutine occupies the main thread, so a new one must run on another thread.
			done := make(chan struct{})
			go func() {
				defer close(done)
				startLocked()
			}()
			<-done
			return
		}
		cmd := exec.Command("sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Errorf("failed to start command: %v", err)
			cmd = nil
		}
		started <- cmd
		// Keep the thread alive until the test has looked up its child.
		<-started
	}
	go startLocked()

	cmd := <-started
	defer close(started)
	require.NotNil(t, cmd)
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	children, err := readChildPIDs(os.Getpid())
	require.NoError(t, err)
	require.Contains(t, children, cmd.Process.Pid)
}

// Test_killCmd_WaitsForDescendants tests that killCmd returns only after the whole process tree has
// exited. A descendant that is still exiting holds its ports, which breaks the restarted bin.
func Test_killCmd_WaitsForDescendants(t *testing.T) {
	e := Engine{config: &Config{}}
	cmd, _, _, err := e.startCmd("for i in $(seq 50); do sleep 60 & done; wait")
	require.NoError(t, err)

	var descendants []int
	require.NoError(t, waitForCondition(t, 5*time.Second, func() bool {
		descendants, _ = collectDescendantPIDs(cmd.Process.Pid)
		return len(descendants) == 50
	}, "descendants to start"))

	_, err = e.killCmd(cmd)
	var running []int
	for _, pid := range descendants {
		if !processExited(pid) {
			running = append(running, pid)
		}
	}
	require.NoError(t, err)
	require.Empty(t, running, "descendants still running after killCmd returned")
}
