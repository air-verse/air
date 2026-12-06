//go:build e2e && windows

package e2e

import (
	"os/exec"
	"strconv"
)

// stopProcess kills air and the app it started. Windows has no SIGINT for
// child processes, and killing only air would leave the app holding files in
// the temp dir, which breaks t.TempDir cleanup.
func stopProcess(cmd *exec.Cmd) error {
	return exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
}
