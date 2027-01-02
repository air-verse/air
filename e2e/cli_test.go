//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Build settings passed as flags must work without any .air.toml.
func TestBuildFlagsWithoutConfigFile(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t, "httpapp")
	require.NoFileExists(t, filepath.Join(dir, ".air.toml"))
	port := freePort(t)
	url := "http://127.0.0.1:" + port

	bin := exe("./out/app")
	startAir(t, dir, []string{"PORT=" + port},
		"--build.cmd", "go build -o "+bin+" .",
		"--build.entrypoint", bin,
	)
	waitForBody(t, url, "v1")
	assert.FileExists(t, filepath.Join(dir, bin))
}

func TestVersionGoesToStdout(t *testing.T) {
	t.Parallel()
	res := runAir(t, t.TempDir(), nil, "-v")
	require.Equal(t, 0, res.exitCode)
	assert.Contains(t, res.stdout, "built with Go")
	assert.Empty(t, res.stderr)
}

func TestVersionWithMissingConfig(t *testing.T) {
	t.Parallel()
	res := runAir(t, t.TempDir(), nil, "-c", "missing.toml", "-v")
	require.Zero(t, res.exitCode)
	assert.Contains(t, res.stdout, "built with Go")
	assert.Empty(t, res.stderr)
}

// A custom banner must not hide the version or add an extra blank line.
func TestVersionWithStartupBanner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		banner string
		prefix string
	}{
		{"custom", "API watcher", "API watcher\nair "},
		{"trailing newline", "API watcher\n", "API watcher\nair "},
		{"disabled", "", "air "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, ".air.toml"), fmt.Sprintf("[misc]\nstartup_banner = %q\n", tc.banner))
			res := runAir(t, dir, nil, "-v")
			require.Zero(t, res.exitCode)
			assert.Empty(t, res.stderr)
			assert.True(t, strings.HasPrefix(res.stdout, tc.prefix), "unexpected version output %q", res.stdout)
			assert.Contains(t, res.stdout, "built with Go")
		})
	}
}

// Release builds stamp the version with -ldflags.
func TestVersionStampedByLinker(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), exe("air"))
	require.NoError(t, buildAir(bin, "-ldflags", "-X main.airVersion=v9.8.7 -X main.goVersion=6.5.4"))
	res := runAirBin(t, bin, t.TempDir(), nil, "-v")
	require.Zero(t, res.exitCode)
	assert.Contains(t, res.stdout, "v9.8.7, built with Go 6.5.4\n")
	assert.Empty(t, res.stderr)
}

// Stamping only one of airVersion or goVersion must not discard it.
func TestVersionPartiallyStampedByLinker(t *testing.T) {
	t.Parallel()
	t.Run("airVersion only", func(t *testing.T) {
		t.Parallel()
		bin := filepath.Join(t.TempDir(), exe("air"))
		require.NoError(t, buildAir(bin, "-ldflags", "-X main.airVersion=v9.8.7"))
		res := runAirBin(t, bin, t.TempDir(), nil, "-v")
		require.Zero(t, res.exitCode)
		assert.Contains(t, res.stdout, "v9.8.7, built with Go "+runtime.Version()+"\n")
		assert.Empty(t, res.stderr)
	})
	t.Run("goVersion only", func(t *testing.T) {
		t.Parallel()
		bin := filepath.Join(t.TempDir(), exe("air"))
		require.NoError(t, buildAir(bin, "-ldflags", "-X main.goVersion=6.5.4"))
		res := runAirBin(t, bin, t.TempDir(), nil, "-v")
		require.Zero(t, res.exitCode)
		assert.Contains(t, res.stdout, ", built with Go 6.5.4\n")
		assert.NotContains(t, res.stdout, "\n, built with Go 6.5.4\n")
		assert.Empty(t, res.stderr)
	})
}

// runMissingRoot runs air on a root that does not exist, so it exits right
// after startup. extra is appended to the config file.
func runMissingRoot(t *testing.T, extra string, args ...string) airResult {
	t.Helper()
	dir := t.TempDir()
	// An absolute tmp_dir keeps air from creating the root along with it.
	// Creating it up front and setting an entrypoint keep stderr free of
	// unrelated messages.
	tmp := filepath.Join(dir, "tmp")
	require.NoError(t, os.Mkdir(tmp, 0o755))
	writeFile(t, filepath.Join(dir, ".air.toml"), fmt.Sprintf(
		"root = %q\ntmp_dir = %q\n[build]\nentrypoint = [\"app\"]\n%s", filepath.Join(dir, "missing"), tmp, extra))
	// NO_COLOR in the caller's environment would override -color always.
	res := runAir(t, dir, []string{"NO_COLOR="}, args...)
	require.Equal(t, 1, res.exitCode)
	assert.Empty(t, res.stdout)
	return res
}

func TestStartupBanner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		config string
		prefix string
	}{
		{"custom", "[misc]\nstartup_banner = \"API watcher\"\n", "API watcher\nfailed to watch"},
		{"trailing newline", "[misc]\nstartup_banner = \"API watcher\\n\"\n", "API watcher\nfailed to watch"},
		{"disabled", "[misc]\nstartup_banner = \"\"\n", "failed to watch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runMissingRoot(t, tc.config)
			assert.True(t, strings.HasPrefix(res.stderr, tc.prefix), "unexpected startup output %q", res.stderr)
		})
	}
}

// Silent mode hides the banner, even a custom one, along with air's logs.
func TestSilentHidesStartupBanner(t *testing.T) {
	t.Parallel()
	res := runMissingRoot(t, "[log]\nsilent = true\n[misc]\nstartup_banner = \"API watcher\"\n")
	assert.Empty(t, res.stderr)
}

// The output is not a terminal here, so only "always" may add escape codes.
func TestColorMode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode    string
		colored bool
	}{
		{"always", true},
		{"never", false},
		{"auto", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			res := runMissingRoot(t, "", "-color", tc.mode)
			assert.Contains(t, res.stderr, "failed to watch")
			assert.Equal(t, tc.colored, strings.Contains(res.stderr, "\x1b["), "stderr %q", res.stderr)
		})
	}
}

func TestColorFlagOverridesConfig(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		config, mode string
		colored      bool
	}{
		{"never", "always", true},
		{"always", "never", false},
		{"always", "auto", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			res := runMissingRoot(t, fmt.Sprintf("[color]\nmode = %q\n", tc.config), "-color", tc.mode)
			assert.Contains(t, res.stderr, "failed to watch")
			assert.Equal(t, tc.colored, strings.Contains(res.stderr, "\x1b["))
		})
	}
}

// -color and --color.mode set the same value, so an invalid one only counts when it comes last.
func TestLastColorFlagWins(t *testing.T) {
	t.Parallel()
	for _, flags := range [][2]string{{"-color", "--color.mode"}, {"--color.mode", "-color"}} {
		t.Run(flags[0]+" first", func(t *testing.T) {
			res := runMissingRoot(t, "", flags[0], "bad", flags[1], "always")
			assert.Contains(t, res.stderr, "failed to watch")
			assert.Contains(t, res.stderr, "\x1b[")

			res = runMissingRoot(t, "", flags[0], "always", flags[1], "bad")
			assert.Contains(t, res.stderr, "unsupported color mode: bad")
		})
	}
}

func TestHelpListsCommandsAndFlags(t *testing.T) {
	t.Parallel()
	res := runAir(t, t.TempDir(), nil, "-h")
	require.Zero(t, res.exitCode)
	assert.Empty(t, res.stdout)
	output := res.stderr
	assert.Contains(t, output, "init")
	assert.Contains(t, output, "-build.cmd")
	assert.Contains(t, output, "-v")
}

func TestInvalidColorMode(t *testing.T) {
	t.Parallel()
	res := runAir(t, t.TempDir(), nil, "-color", "invalid", "-v")
	assert.NotZero(t, res.exitCode)
	assert.Contains(t, res.stderr, "unsupported color mode: invalid")
	assert.Empty(t, res.stdout)
}

// The config written by `air init` must be usable as is.
func TestInitWritesWorkingConfig(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t, "httpapp")
	res := runAir(t, dir, nil, "init")
	require.Equal(t, 0, res.exitCode)
	require.FileExists(t, filepath.Join(dir, ".air.toml"))

	port := freePort(t)
	startAir(t, dir, []string{"PORT=" + port})
	waitForBody(t, "http://127.0.0.1:"+port, "v1")
}

// A second init must fail and leave the existing config alone.
func TestInitKeepsExistingConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ".air.toml")
	const content = "tmp_dir = \"mine\"\n"
	writeFile(t, cfgPath, content)
	res := runAir(t, dir, nil, "init")
	assert.Equal(t, 1, res.exitCode)
	assert.Contains(t, res.stderr, "Failed writing default config: configuration already exists")
	got, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, content, string(got))
}

func TestMissingRootFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// An absolute tmp_dir keeps air from creating the root along with it.
	writeFile(t, filepath.Join(dir, ".air.toml"), fmt.Sprintf("root = %q\ntmp_dir = %q\n",
		filepath.Join(dir, "missing"), filepath.Join(dir, "tmp")))
	res := runAir(t, dir, nil)
	assert.Equal(t, 1, res.exitCode)
	assert.Contains(t, res.stdout+res.stderr, "failed to watch")
}

func TestUncreatableTmpDirFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// A dangling link looks missing to air, but no directory can be created over it.
	if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "tmp")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	writeFile(t, filepath.Join(dir, ".air.toml"), "tmp_dir = \"tmp\"\n")
	res := runAir(t, dir, nil)
	assert.Equal(t, 1, res.exitCode)
	assert.Contains(t, res.stdout+res.stderr, "failed to mkdir")
}

func TestConfigFlagLoadsCustomFile(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t, "httpapp")
	bin := exe("./custombin/app")
	writeFile(t, filepath.Join(dir, "custom.toml"), `
[build]
  cmd = "go build -o `+bin+` ."
  entrypoint = ["`+bin+`"]
`)
	port := freePort(t)
	startAir(t, dir, []string{"PORT=" + port}, "-c", "custom.toml")
	waitForBody(t, "http://127.0.0.1:"+port, "v1")
	assert.FileExists(t, filepath.Join(dir, bin))
}

// A broken config must stop air with a clear error, not be silently ignored.
func TestMalformedConfigFails(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t, "httpapp")
	writeFile(t, filepath.Join(dir, ".air.toml"), "[build\n  cmd = \"go build .\"\n")
	res := runAir(t, dir, nil)
	assert.NotEqual(t, 0, res.exitCode)
	assert.Contains(t, res.stderr, "failed to parse .air.toml")
}

func TestMissingConfigFileFails(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t, "httpapp")
	res := runAir(t, dir, nil, "-c", "missing.toml")
	assert.NotEqual(t, 0, res.exitCode)
	assert.Contains(t, res.stderr, "missing.toml")
}

// air's own logs go to stderr; the app's stdout stays on stdout.
func TestOutputStreams(t *testing.T) {
	t.Parallel()
	_, _, air := startHTTPApp(t)
	air.waitForLogCount(t, "httpapp: listening", 1)

	assert.Contains(t, air.stdout.String(), "httpapp: listening")
	assert.NotContains(t, air.stdout.String(), "building...")
	assert.Contains(t, air.stderr.String(), "building...")
	assert.NotContains(t, air.stderr.String(), "httpapp: listening")
}

// Debug mode notice is air's own diagnostic output, so it belongs on stderr.
func TestDebugModeGoesToStderr(t *testing.T) {
	t.Parallel()
	res := runMissingRoot(t, "", "-d")
	assert.Empty(t, res.stdout)
	assert.Contains(t, res.stderr, "[debug] mode")

	silent := runMissingRoot(t, "[log]\nsilent = true\n", "-d")
	assert.Empty(t, silent.stdout)
	assert.Empty(t, silent.stderr)
}

// Running in the home directory would watch far too many files.
func TestRefusesHomeDirectory(t *testing.T) {
	t.Parallel()
	// Resolve symlinks: on macOS t.TempDir() lives under /var, which is a
	// symlink to /private/var, and air compares resolved paths.
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	res := runAir(t, home, []string{"HOME=" + home, "USERPROFILE=" + home})
	assert.NotEqual(t, 0, res.exitCode)
	assert.Contains(t, res.stderr, "refusing to run in home directory")
}

// A nested custom tmp_dir must be created and used for the default build.
func TestCustomTmpDir(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t, "httpapp")
	writeFile(t, filepath.Join(dir, ".air.toml"), "tmp_dir = \"build/out/tmp\"\n")
	port := freePort(t)
	startAir(t, dir, []string{"PORT=" + port})
	waitForBody(t, "http://127.0.0.1:"+port, "v1")

	assert.FileExists(t, filepath.Join(dir, "build", "out", "tmp", exe("main")))
	assert.NoDirExists(t, filepath.Join(dir, "tmp"))
}

// env_files are read before each build, so the app sees new values after
// the next rebuild.
func TestEnvFileIsLoaded(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t, "httpapp")
	writeFile(t, filepath.Join(dir, ".air.toml"), "env_files = [\".env\"]\n")
	envFile := filepath.Join(dir, ".env")
	writeFile(t, envFile, "APP_MSG=from-env\n")
	port := freePort(t)
	url := "http://127.0.0.1:" + port
	startAir(t, dir, []string{"PORT=" + port})
	waitForBody(t, url, "from-env")

	writeFile(t, envFile, "APP_MSG=from-env-2\n")
	replaceInFile(t, filepath.Join(dir, "main.go"), `"v1"`, `"v2"`)
	waitForBody(t, url, "from-env-2")
}
