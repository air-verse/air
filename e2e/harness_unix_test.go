//go:build e2e && !windows

package e2e

import (
	"os"
	"os/exec"
)

// stopProcess asks air to shut down the way Ctrl-C does, so it can stop the
// app it started.
func stopProcess(cmd *exec.Cmd) error {
	return cmd.Process.Signal(os.Interrupt)
}
