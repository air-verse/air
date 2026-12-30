package runner

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp/syntax"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigLoadFailures(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(airWd, dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, dftTOML), []byte("[build"), 0o600))

	for name, load := range map[string]func(string, map[string]TomlInfo) (*Config, error){
		"run":     InitConfig,
		"display": InitConfigForDisplay,
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := load("", nil)
			require.ErrorContains(t, err, "failed to parse "+dftTOML)
			assert.Nil(t, cfg)

			cfg, err = load(filepath.Join(dir, "missing.toml"), nil)
			require.ErrorIs(t, err, os.ErrNotExist)
			assert.Nil(t, cfg)
		})
	}
}

func TestInitConfigInvalidExcludeRegex(t *testing.T) {
	t.Setenv(airWd, "")
	for _, tt := range []struct{ name, config, want string }{
		{"build", "[build]", `failed to compile regex "("`},
		{"rule", `[[build.rules]]
name = "assets"
cmd = "make assets"
include_ext = ["css"]`, `build.rules[0] (assets): failed to compile regex "("`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), dftTOML)
			require.NoError(t, os.WriteFile(path, []byte(tt.config+"\n"+`exclude_regex = ["("]`), 0o600))
			_, err := InitConfig(path, nil)
			require.ErrorContains(t, err, tt.want)
			var regexErr *syntax.Error
			require.ErrorAs(t, err, &regexErr)
			assert.Equal(t, syntax.ErrMissingParen, regexErr.Code)
		})
	}
}

func TestConfigWorkingDirectoryOverride(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(t.TempDir())
	t.Setenv(airWd, dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, dftTOML), []byte(`root = "other"
[build]
entrypoint = ["local-server", "serve"]
include_dir = [" ", "src"]
[[build.rules]]
cmd = "make assets"
include_dir = [" ", "web"]
include_ext = ["css"]`), 0o600))
	t.Setenv("PATH", dir)

	display, err := InitConfigForDisplay("", nil)
	require.NoError(t, err)
	assert.Equal(t, "other", display.Root)
	assert.Equal(t, "local-server", display.Build.Entrypoint.binary())
	assert.NoFileExists(t, dftTOML)

	cfg, err := InitConfig("", nil)
	require.NoError(t, err)
	root, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	assert.Equal(t, root, cfg.Root)
	assert.FileExists(t, dftTOML)
	assert.Equal(t, entrypoint{filepath.Join(root, "local-server"), "serve"}, cfg.Build.Entrypoint)
	e := Engine{config: cfg}
	include, walk := e.checkIncludeDir(filepath.Join(root, "other"))
	assert.False(t, include)
	assert.False(t, walk)
	assert.Equal(t, 0, e.matchRuleIndex(filepath.Join(root, "web", "style.css")))
	assert.Equal(t, -1, e.matchRuleIndex(filepath.Join(root, "other", "style.css")))
}

func TestConfigMissingWorkingDirectory(t *testing.T) {
	t.Setenv(airWd, filepath.Join(t.TempDir(), "missing"))
	_, err := InitConfig("", nil)
	require.ErrorIs(t, err, os.ErrNotExist)
	var pathErr *os.PathError
	require.ErrorAs(t, err, &pathErr)
	assert.Equal(t, "chdir", pathErr.Op)
}

func TestWriteDefaultConfigPreservesExistingFile(t *testing.T) {
	t.Chdir(t.TempDir())
	const original = `tmp_dir = "custom"`
	require.NoError(t, os.WriteFile(dftTOML, []byte(original), 0o600))
	_, err := writeDefaultConfig()
	require.ErrorContains(t, err, "configuration already exists")
	data, err := os.ReadFile(dftTOML)
	require.NoError(t, err)
	assert.Equal(t, original, string(data))
}

func TestConfigSymlinkErrors(t *testing.T) {
	if runtime.GOOS == PlatformWindows {
		t.Skip("creating symlinks may require elevated privileges on Windows")
	}
	t.Run("root loop", func(t *testing.T) {
		t.Setenv(airWd, "")
		t.Chdir(t.TempDir())
		require.NoError(t, os.Symlink("loop", "loop"))
		require.NoError(t, os.WriteFile(dftTOML, []byte(`root = "loop"`), 0o600))
		_, err := InitConfig(dftTOML, nil)
		require.ErrorContains(t, err, "unexpected error while dereferencing")
	})
	for _, tt := range []struct{ name, target, want string }{
		{"loop", dftTOML, "failed to check for existing configuration"},
		{"missing parent", "missing/config.toml", "failed to create a new configuration"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			require.NoError(t, os.Symlink(tt.target, dftTOML))
			_, err := writeDefaultConfig()
			require.ErrorContains(t, err, tt.want)
			target, err := os.Readlink(dftTOML)
			require.NoError(t, err)
			assert.Equal(t, tt.target, target)
		})
	}
}

func TestConfigFlagOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), dftTOML)
	require.NoError(t, os.WriteFile(path, []byte(`[build]
include_ext = ["html"]
kill_delay = 99`), 0o600))

	t.Run("unset values keep file settings", func(t *testing.T) {
		args := map[string]TomlInfo{"build.include_ext": {}, "build.kill_delay": {}}
		cfg, err := InitConfigForDisplay(path, args)
		require.NoError(t, err)
		assert.Equal(t, []string{"html"}, cfg.Build.IncludeExt)
		assert.Equal(t, 99*time.Millisecond, cfg.killDelay())
	})

	for _, tt := range []struct {
		value string
		want  time.Duration
	}{
		{"125", 125 * time.Millisecond},
		{"1.2345s", 1234 * time.Millisecond},
		{"500us", 0},
	} {
		t.Run(tt.value, func(t *testing.T) {
			fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
			args := ParseConfigFlag(fs)
			require.NoError(t, fs.Parse([]string{"--build.include_ext=", "--build.kill_delay", tt.value}))
			cfg, err := InitConfigForDisplay(path, args)
			require.NoError(t, err)
			assert.Empty(t, cfg.Build.IncludeExt)
			assert.Equal(t, tt.want, cfg.killDelay())
		})
	}
}

func TestConfigPlatformCommandOverrides(t *testing.T) {
	switch runtime.GOOS {
	case PlatformWindows, PlatformDarwin, PlatformLinux:
	default:
		t.Skip("no build overrides for this OS")
	}
	const base = `[build]
cmd = "make"
bin = "app"
post_cmd = ["make clean"]
full_bin = "run app"

[build.%s]
bin = "server"
post_cmd = []
full_bin = "run server"`
	path := filepath.Join(t.TempDir(), dftTOML)
	require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf(base, runtime.GOOS)), 0o600))

	cfg, err := InitConfigForDisplay(path, nil)
	require.NoError(t, err)
	assert.Equal(t, "make", cfg.Build.Cmd)
	assert.Equal(t, "server", cfg.Build.Bin)
	assert.Empty(t, cfg.Build.PostCmd)
	assert.Equal(t, "run server", cfg.Build.FullBin)
}

func TestWindowsTmpDirPaths(t *testing.T) {
	for _, tt := range []struct{ dir, bin, cmd string }{
		{`x`, `x\main.exe`, "go build -o ./x/main.exe ."},
		{`d:\out`, `d:\out\main.exe`, "go build -o d:/out/main.exe ."},
		{`\\server\share\build dir`, `\\server\share\build dir\main.exe`, `go build -o "//server/share/build dir/main.exe" .`},
	} {
		t.Run(tt.dir, func(t *testing.T) {
			cfg := defaultConfigForOS(PlatformWindows)
			cfg.TmpDir = tt.dir
			cfg.Build.ExcludeDir = []string{"assets", "tmp", "vendor", "custom"}
			cfg.adjustDefaultsForTmpDirWithOS(PlatformWindows)
			assert.Equal(t, tt.bin, cfg.Build.Bin)
			assert.Equal(t, tt.cmd, cfg.Build.Cmd)
			assert.Equal(t, []string{"assets", "tmp", "vendor", "custom"}, cfg.Build.ExcludeDir)
		})
	}
}

func TestEmptyDirectoryFlagsRestoreDefaults(t *testing.T) {
	t.Setenv(airWd, "")
	path := filepath.Join(t.TempDir(), dftTOML)
	require.NoError(t, os.WriteFile(path, []byte("tmp_dir = 'out'\ntestdata_dir = 'fixtures'"), 0o600))

	fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
	args := ParseConfigFlag(fs)
	require.NoError(t, fs.Parse([]string{"--tmp_dir=", "--testdata_dir=", "--build.delay=75"}))
	cfg, err := InitConfig(path, args)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(cfg.Root, "tmp"), cfg.tmpPath())
	assert.Equal(t, filepath.Join(cfg.Root, "testdata"), cfg.testDataPath())
	assert.Equal(t, 75*time.Millisecond, cfg.buildDelay())
}
