package runner

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildErrorLogFullDevice(t *testing.T) {
	cfg := defaultConfig()
	cfg.Build.Log = "/dev/full"
	info, err := os.Stat(cfg.Build.Log)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeCharDevice)
	e := Engine{config: &cfg}
	require.ErrorIs(t, e.writeBuildErrorLog("build failed"), syscall.ENOSPC)
}

// On Linux getcwd returns ENOENT once the working directory is unlinked.
func TestRemovedWorkingDirectory(t *testing.T) {
	t.Setenv(airWd, "")
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.Remove(dir))

	_, err := readConfByName(dftTOML)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = expandPath("src")
	require.ErrorContains(t, err, "error getting absolute path")
	require.ErrorIs(t, err, os.ErrNotExist)

	dangerous, reason := isDangerousRoot("src")
	assert.False(t, dangerous)
	assert.Empty(t, reason)

	cfg := defaultConfig()
	e := Engine{config: &cfg}
	assert.False(t, e.isBinPath(cfg.Build.Bin))
	assert.False(t, e.isBinPath(filepath.Join(dir, "tmp", "main")))
}
