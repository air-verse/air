package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWaitForEngineStateTimeout(t *testing.T) {
	for _, tt := range []struct {
		name string
		ci   string
		want string
	}{
		{"local", "", "10ms"},
		{"CI", "true", "20ms"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CI", tt.ci)
			var e Engine
			err := waitForEngineState(t, &e, true, 10*time.Millisecond)
			require.EqualError(t, err, "timeout waiting for: engine running=true (timeout: "+tt.want+")")

			e.running.Store(true)
			require.NoError(t, waitForEngineState(t, &e, true, 0))
		})
	}
}

// Run fatal paths in a subprocess so a failed directory change cannot affect other tests.
func TestChdirFailure(t *testing.T) {
	switch os.Getenv("AIR_TEST_CHDIR") {
	case "missing target":
		chdir(t, filepath.Join(t.TempDir(), "missing"))
		return
	case "missing original":
		original := t.TempDir()
		t.Chdir(original)
		chdir(t, t.TempDir())
		require.NoError(t, os.Remove(original))
		return
	}

	for _, tt := range []struct {
		name string
		want string
	}{
		{"missing target", "failed to change working directory"},
		{"missing original", "failed to restore working directory"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestChdirFailure$")
			cmd.Env = append(os.Environ(), "AIR_TEST_CHDIR="+tt.name)
			output, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr)
			require.Equal(t, 1, exitErr.ExitCode())
			require.Contains(t, string(output), tt.want)
		})
	}
}
