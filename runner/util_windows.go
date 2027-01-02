//go:build windows

package runner

import (
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func (e *Engine) killCmd(cmd *exec.Cmd) (pid int, err error) {
	pid = cmd.Process.Pid

	// On Windows, SIGINT is not supported for process trees
	// Use TASKKILL to forcefully terminate the process hierarchy
	if e.config.Build.SendInterrupt {
		e.mainLog("send_interrupt is not supported on Windows, using TASKKILL instead")
	}

	// Single TASKKILL execution to avoid double-kill bug
	e.mainDebug("sending TASKKILL to process tree")
	err = killProcessTree(pid)
	if err != nil {
		// Fall back to terminating the direct process so Wait cannot hang when
		// TASKKILL is unavailable or fails while the process is still alive.
		_ = cmd.Process.Kill()
	}

	// Wait for process to terminate and release resources
	_, _ = cmd.Process.Wait()

	return pid, err
}

// killProcessTree force-kills pid and its descendants without waiting for them.
func killProcessTree(pid int) error {
	killCmd := exec.Command("TASKKILL", "/F", "/T", "/PID", strconv.Itoa(pid))

	// Hide the taskkill console window
	killCmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW,
	}

	return killCmd.Run()
}

// newCmd returns an unstarted PowerShell command for cmd.
func (e *Engine) newCmd(cmd string) *exec.Cmd {
	if !strings.Contains(strings.ToLower(cmd), ".exe") {
		e.runnerLog("CMD will not recognize non .exe file for execution, path: %s", cmd)
	}

	// Keep PowerShell to avoid cmd.exe sound issues (#707)
	// Use -NoProfile and -NonInteractive for better performance
	return exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", cmd)
}
