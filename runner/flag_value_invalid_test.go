package runner

import (
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInvalidFlagValuesAreRejected(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"--build.delay", "abc"},
		{"--build.delay", "1.5"},
		{"--build.poll", "yesplease"},
		{"--proxy.proxy_port", "xyz"},
		{"--build.kill_delay", "soon"},
	} {
		fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
		cmdArgs := ParseConfigFlag(fs)
		require.NoError(t, fs.Parse(args))

		err := validateArgs(cmdArgs)
		require.Error(t, err, "args %v", args)
		assert.Contains(t, err.Error(), args[0])
		assert.Contains(t, err.Error(), args[1])
	}
}

func TestValidFlagValuesPassValidation(t *testing.T) {
	t.Parallel()

	fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
	cmdArgs := ParseConfigFlag(fs)
	require.NoError(t, fs.Parse([]string{
		"--build.delay", "250",
		"--build.poll", "true",
		"--proxy.proxy_port", "8090",
		"--build.kill_delay", "1.5s",
		"--build.cmd", "go build .",
	}))
	assert.NoError(t, validateArgs(cmdArgs))

	// a bare number is still a valid kill_delay millisecond count
	fs = flag.NewFlagSet(t.Name(), flag.ContinueOnError)
	cmdArgs = ParseConfigFlag(fs)
	require.NoError(t, fs.Parse([]string{"--build.kill_delay", "1000"}))
	assert.NoError(t, validateArgs(cmdArgs))
}

func TestInitConfigRejectsInvalidFlagValue(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), ".air.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("[build]\ndelay = 500\n"), 0o644))

	fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
	cmdArgs := ParseConfigFlag(fs)
	require.NoError(t, fs.Parse([]string{"--build.delay", "abc"}))

	_, err := InitConfig(cfgPath, cmdArgs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--build.delay")
}

func TestInitConfigForDisplayRejectsInvalidFlagValue(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), ".air.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("[build]\ndelay = 500\n"), 0o644))

	fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
	cmdArgs := ParseConfigFlag(fs)
	require.NoError(t, fs.Parse([]string{"--build.delay", "abc"}))

	_, err := InitConfigForDisplay(cfgPath, cmdArgs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--build.delay")
	assert.Contains(t, err.Error(), "abc")
}
