//go:build e2e && windows

package e2e

import (
	"fmt"
	"os/exec"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// startProcess starts air inside a job object; cancelling cmd terminates the
// job. Windows has no SIGINT for child processes, and `taskkill /T` can miss
// an app that air's PowerShell starts while the tree is being killed. Such an
// orphan holds air's output pipes and files in the temp dir, which stalls
// cmd.Wait and breaks t.TempDir cleanup. Every process air starts joins its
// job, so terminating the job kills them all.
func startProcess(t *testing.T, cmd *exec.Cmd) error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("create job object: %w", err)
	}
	// Also kill whatever is left when the handle closes, even if the test
	// binary itself dies.
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("configure job object: %w", err)
	}
	// Registered before the caller's stop cleanup, so it runs after it.
	t.Cleanup(func() { _ = windows.CloseHandle(job) })

	cmd.Cancel = func() error { return windows.TerminateJobObject(job, 1) }
	if err := cmd.Start(); err != nil {
		return err
	}
	// air loads its config before it starts any child, so assigning it right
	// after Start puts its whole process tree in the job.
	if err := assignToJob(job, cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	return nil
}

func assignToJob(job windows.Handle, pid int) error {
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return fmt.Errorf("open air process: %w", err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	if err := windows.AssignProcessToJobObject(job, h); err != nil {
		return fmt.Errorf("assign air to job object: %w", err)
	}
	return nil
}
