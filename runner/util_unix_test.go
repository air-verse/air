//go:build unix

package runner

import (
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStartCmdInvalidArgument(t *testing.T) {
	e := Engine{config: &Config{}}
	cmd, stdout, stderr, err := e.startCmd("echo a\x00b")
	require.ErrorIs(t, err, syscall.EINVAL)
	require.Nil(t, cmd)
	require.Nil(t, stdout)
	require.Nil(t, stderr)
}

func TestKillCmdAlreadyExited(t *testing.T) {
	e := Engine{config: &Config{}}
	e.config.Build.SendInterrupt = true
	cmd := e.newCmd("exit 0")
	require.NoError(t, cmd.Run())

	pid, err := e.killCmd(cmd)
	require.ErrorIs(t, err, syscall.ESRCH)
	require.Equal(t, cmd.Process.Pid, pid)
}

func TestKillProcessTree(t *testing.T) {
	e := Engine{config: &Config{}}
	cmd := e.newCmd("exec sleep 30")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	require.NoError(t, killProcessTree(cmd.Process.Pid))
	require.Error(t, cmd.Wait())
	require.Equal(t, syscall.SIGKILL, cmd.ProcessState.Sys().(syscall.WaitStatus).Signal())
}
