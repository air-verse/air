package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// descendantExitTimeout bounds the wait for killed descendants to exit. It is shorter than
// stopBinGrace so killCmd still returns before stopBin gives up on it.
const descendantExitTimeout = 3 * time.Second

func (e *Engine) killCmd(cmd *exec.Cmd) (pid int, err error) {
	pid = cmd.Process.Pid

	// Start a goroutine to wait for the process to exit
	done := make(chan struct{})
	go func() {
		_, _ = cmd.Process.Wait()
		close(done)
	}()

	// If not using send_interrupt, just kill immediately
	if !e.config.Build.SendInterrupt {
		e.mainDebug("sending SIGKILL to process tree")
		killed, err := signalProcessTree(pid, syscall.SIGKILL)
		<-done // Wait for process to exit
		waitForExit(killed, descendantExitTimeout)
		return pid, err
	}

	// Send SIGINT first to allow graceful shutdown
	e.mainDebug("sending interrupt to process tree")
	if err = sendSignalToProcessTree(pid, syscall.SIGINT); err != nil {
		return
	}

	killDelay := e.config.killDelay()
	e.mainDebug("waiting up to %s for graceful shutdown", killDelay.String())

	// Wait for either the process to exit gracefully or the kill delay to expire
	select {
	case <-done:
		// Process exited gracefully after SIGINT - excellent!
		e.mainDebug("process exited gracefully after SIGINT")
		return
	case <-time.After(killDelay):
		// Timeout expired, need to force kill
		e.mainDebug("kill delay expired, sending SIGKILL")
		killed, err := signalProcessTree(pid, syscall.SIGKILL)
		<-done // Wait for process to exit after SIGKILL
		waitForExit(killed, descendantExitTimeout)
		return pid, err
	}
}

// killProcessTree force-kills pid and its descendants without waiting for them.
func killProcessTree(pid int) error {
	return sendSignalToProcessTree(pid, syscall.SIGKILL)
}

// newCmd returns an unstarted shell command for cmd in its own process group.
func (e *Engine) newCmd(cmd string) *exec.Cmd {
	c := exec.Command("/bin/sh", "-c", cmd)
	// Set Setpgid to create a new process group (not possible when using pty)
	c.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
	return c
}

func (e *Engine) startCmd(cmd string) (*exec.Cmd, io.ReadCloser, io.ReadCloser, error) {
	c := e.newCmd(cmd)

	stderr, err := c.StderrPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	stdout, err := c.StdoutPipe()
	if err != nil {
		return nil, nil, nil, err
	}

	c.Stdout = os.Stdout
	c.Stderr = os.Stderr

	err = c.Start()
	if err != nil {
		return nil, nil, nil, err
	}
	return c, stdout, stderr, nil
}

func sendSignalToProcessTree(pid int, sig syscall.Signal) error {
	_, err := signalProcessTree(pid, sig)
	return err
}

// signalProcessTree signals pid and its descendants. It returns the descendants that were signaled.
func signalProcessTree(pid int, sig syscall.Signal) ([]int, error) {
	descendants, descendantsErr := collectDescendantPIDs(pid)
	var errs []error

	if descendantsErr != nil && !errors.Is(descendantsErr, os.ErrNotExist) {
		errs = append(errs, descendantsErr)
	}

	// Try to signal the whole process group first.
	groupErr := syscall.Kill(-pid, sig)
	if groupErr != nil && !errors.Is(groupErr, syscall.EPERM) && !errors.Is(groupErr, syscall.ESRCH) {
		errs = append(errs, groupErr)
	}

	// Always signal the root pid as well in case it moved to another process group.
	procErr := syscall.Kill(pid, sig)
	if procErr != nil && !errors.Is(procErr, syscall.ESRCH) {
		errs = append(errs, procErr)
	}

	// Send signals to descendants concurrently for better performance
	var wg sync.WaitGroup
	var mu sync.Mutex
	var signaled []int
	for _, child := range descendants {
		wg.Add(1)
		go func(childPID int) {
			defer wg.Done()
			err := syscall.Kill(childPID, sig)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				signaled = append(signaled, childPID)
			} else if !errors.Is(err, syscall.ESRCH) {
				errs = append(errs, err)
			}
		}(child)
	}
	wg.Wait()

	if len(errs) == 0 && errors.Is(groupErr, syscall.ESRCH) && errors.Is(procErr, syscall.ESRCH) {
		return signaled, syscall.ESRCH
	}

	return signaled, errors.Join(errs...)
}

// waitForExit waits until every pid has exited or timeout expires. Descendants are not our
// children, so wait(2) cannot be used. Until they exit they keep their ports and files open, which
// makes a restarted bin fail with "address already in use".
func waitForExit(pids []int, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for _, pid := range pids {
		for !processExited(pid) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}
}

// processExited reports whether pid is gone or a zombie whose threads have all exited. A zombie
// counts because nothing may ever reap it, e.g. when Air is PID 1 in a container. The remaining
// threads matter because they keep the open files of a zombie main thread alive.
func processExited(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	// The state follows the command name, which is in parentheses and may contain any character.
	stat := string(data)
	state := strings.TrimSpace(stat[strings.LastIndex(stat, ")")+1:])
	if !strings.HasPrefix(state, "Z") && !strings.HasPrefix(state, "X") {
		return false
	}
	threads, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	return err != nil || len(threads) <= 1
}

func collectDescendantPIDs(pid int) ([]int, error) {
	children, err := readChildPIDs(pid)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	var (
		allChildren = make([]int, 0, len(children))
		errs        []error
	)
	for _, child := range children {
		allChildren = append(allChildren, child)
		descendants, err := collectDescendantPIDs(child)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			errs = append(errs, err)
			continue
		}
		allChildren = append(allChildren, descendants...)
	}

	return allChildren, errors.Join(errs...)
}

// readChildPIDs returns the children of every thread of pid. The kernel lists a child under the
// thread that forked it, which for a Go program such as dlv can be any thread.
func readChildPIDs(pid int) ([]int, error) {
	taskDir := fmt.Sprintf("/proc/%d/task", pid)
	threads, err := os.ReadDir(taskDir)
	if err != nil {
		return nil, err
	}

	var children []int
	for _, thread := range threads {
		data, err := os.ReadFile(filepath.Join(taskDir, thread.Name(), "children"))
		if err != nil {
			// The thread may have exited since it was listed.
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			return nil, err
		}
		for _, field := range strings.Fields(string(data)) {
			childPID, err := strconv.Atoi(field)
			if err != nil {
				continue
			}
			children = append(children, childPID)
		}
	}

	return children, nil
}
