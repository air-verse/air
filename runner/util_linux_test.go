package runner

import (
	"errors"
	"net"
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
		cmd, err := e.startCmd("sh _testdata/run-many-processes.sh")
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

	children, err := readChildPIDs(procDir, os.Getpid())
	require.NoError(t, err)
	require.Contains(t, children, cmd.Process.Pid)
}

// An unreadable process must not hide the rest of the tree, or those processes would be left running.
func TestCollectDescendantPIDsPartialFailure(t *testing.T) {
	proc := t.TempDir()
	writeChildren := func(pid, tid, children string) {
		dir := filepath.Join(proc, pid, "task", tid)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "children"), []byte(children), 0o600))
	}
	writeChildren("1", "1", "2 invalid ")
	writeChildren("2", "2", "3 4 ")
	// A directory in place of the children file makes the read fail, even for root.
	require.NoError(t, os.MkdirAll(filepath.Join(proc, "3", "task", "3", "children"), 0o755))
	// Thread 40 exited after it was listed, and so did process 5.
	writeChildren("4", "4", "5 ")
	require.NoError(t, os.MkdirAll(filepath.Join(proc, "4", "task", "40"), 0o755))

	pids, err := collectDescendantPIDs(proc, 1)
	require.ErrorIs(t, err, syscall.EISDIR)
	require.Equal(t, []int{2, 3, 4, 5}, pids)
}

func Test_killCmd_WaitsForDescendants(t *testing.T) {
	// Every sleep inherits the listener. The port stays busy until the last copy closes.
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	addr := listener.Addr().String()
	file, err := listener.File()
	require.NoError(t, listener.Close())
	require.NoError(t, err)

	e := Engine{config: &Config{}}
	cmd := e.newCmd("for i in $(seq 50); do sleep 60 & done; exec 3>&-; wait")
	cmd.ExtraFiles = []*os.File{file}
	err = cmd.Start()
	require.NoError(t, file.Close())
	require.NoError(t, err)
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			_ = killProcessTree(cmd.Process.Pid)
			_ = cmd.Wait()
		}
	})

	// Wait for the shell to close its copy so only the descendants can block the bind.
	shellFD := filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), "fd", "3")
	require.NoError(t, waitForCondition(t, 5*time.Second, func() bool {
		descendants, _ := collectDescendantPIDs(procDir, cmd.Process.Pid)
		_, err := os.Lstat(shellFD)
		return len(descendants) == 50 && errors.Is(err, os.ErrNotExist)
	}, "descendants to start and the shell to close its listener"))

	probe, err := net.Listen("tcp4", addr)
	if err == nil {
		_ = probe.Close()
	}
	require.ErrorIs(t, err, syscall.EADDRINUSE)

	_, err = e.killCmd(cmd)
	stopped = true
	require.NoError(t, err)
	rebound, err := net.Listen("tcp4", addr)
	require.NoError(t, err, "descendants still hold the listener after killCmd returned")
	require.NoError(t, rebound.Close())
}

func TestSignalProcessTreeReportsDescendants(t *testing.T) {
	e := Engine{config: &Config{}}
	cmd := e.newCmd("sleep 30 & echo $! > child; wait")
	cmd.Dir = t.TempDir()
	require.NoError(t, cmd.Start())
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})

	var child int
	require.NoError(t, waitForCondition(t, 5*time.Second, func() bool {
		data, err := os.ReadFile(filepath.Join(cmd.Dir, "child"))
		if err != nil {
			return false
		}
		child, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil
	}, "shell to publish its child's PID"))

	// An invalid signal must not count any descendants as signaled.
	signaled, err := signalProcessTree(pid, syscall.Signal(999))
	require.ErrorIs(t, err, syscall.EINVAL)
	require.Empty(t, signaled)

	// Signal zero checks that the same tree is still alive without terminating it.
	signaled, err = signalProcessTree(pid, 0)
	require.NoError(t, err)
	require.Equal(t, []int{child}, signaled)
}

func TestProcessExitedBeforeAndAfterReaping(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid
	require.False(t, processExited(pid))

	// Until Wait reaps the child, its zombie still has a /proc entry.
	require.NoError(t, cmd.Process.Kill())
	waitForExit([]int{pid}, 5*time.Second)
	require.True(t, processExited(pid))
	require.NoError(t, syscall.Kill(pid, 0))

	require.Error(t, cmd.Wait())
	require.True(t, processExited(pid))
}
