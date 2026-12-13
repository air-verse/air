//go:build e2e && !windows

package e2e

import (
	"os"
	"os/exec"
	"testing"
)

// startProcess starts air; cancelling cmd asks air to shut down the way
// Ctrl-C does, so it can stop the app it started.
func startProcess(_ *testing.T, cmd *exec.Cmd) error {
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	return cmd.Start()
}
