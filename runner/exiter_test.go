package runner

import (
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDefaultExiter(t *testing.T) {
	const code = 42
	if os.Getenv("AIR_TEST_EXIT") == "1" {
		defaultExiter{}.Exit(code)
		t.Fatal("Exit returned")
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDefaultExiter$")
	cmd.Env = append(os.Environ(), "AIR_TEST_EXIT=1")
	var exitErr *exec.ExitError
	require.ErrorAs(t, cmd.Run(), &exitErr)
	require.Equal(t, code, exitErr.ExitCode())
}
