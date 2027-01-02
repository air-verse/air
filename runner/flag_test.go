package runner

import (
	"bytes"
	"flag"
	"log"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFlag(t *testing.T) {
	t.Parallel()
	// table driven tests
	type testCase struct {
		name     string
		args     []string
		expected string
		key      string
	}
	testCases := []testCase{
		{
			name:     "proxy bind address",
			args:     []string{"--proxy.bind", "0.0.0.0"},
			expected: "0.0.0.0",
			key:      "proxy.bind",
		},
		{
			name:     "test1",
			args:     []string{"--build.cmd", "go build -o ./tmp/main ."},
			expected: "go build -o ./tmp/main .",
			key:      "build.cmd",
		},
		{
			name:     "tmp dir test",
			args:     []string{"--tmp_dir", "test"},
			expected: "test",
			key:      "tmp_dir",
		},
		{
			name:     "check bool",
			args:     []string{"--build.exclude_unchanged", "true"},
			expected: "true",
			key:      "build.exclude_unchanged",
		},
		{
			name:     "check int",
			args:     []string{"--build.kill_delay", "1000"},
			expected: "1000",
			key:      "build.kill_delay",
		},
		{
			name:     "check exclude_regex",
			args:     []string{"--build.exclude_regex", `["_test.go"]`},
			expected: `["_test.go"]`,
			key:      "build.exclude_regex",
		},
		{
			name:     "repeated slice flag appends",
			args:     []string{"--env_files", "a,b", "--env_files", "c", "--env_files", "d,e"},
			expected: "a,b,c,d,e",
			key:      "env_files",
		},
		{
			name:     "repeated slice flag overrides default on first use",
			args:     []string{"--build.exclude_dir", "foo", "--build.exclude_dir", "bar"},
			expected: "foo,bar",
			key:      "build.exclude_dir",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			flag := flag.NewFlagSet(t.Name(), flag.ExitOnError)
			cmdArgs := ParseConfigFlag(flag)
			require.NoError(t, flag.Parse(tc.args))
			assert.Equal(t, tc.expected, *cmdArgs[tc.key].Value)
		})
	}
}

func TestFlagSkipsPlatformOverrides(t *testing.T) {
	t.Parallel()
	flag := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
	cmdArgs := ParseConfigFlag(flag)
	for _, name := range []string{"windows", "darwin", "linux"} {
		assert.Nil(t, flag.Lookup("build."+name+",omitempty"))
		assert.Nil(t, flag.Lookup("build."+name))
	}
	for key := range cmdArgs {
		assert.NotContains(t, key, ",")
	}
}

func TestFlagPointerDefaultIsEmpty(t *testing.T) {
	fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
	var help bytes.Buffer
	fs.SetOutput(&help)
	cmdArgs := ParseConfigFlag(fs)

	bannerFlag := fs.Lookup("misc.startup_banner")
	require.NotNil(t, bannerFlag)
	assert.Empty(t, bannerFlag.DefValue)
	fs.PrintDefaults()
	assert.NotContains(t, help.String(), "<nil>")

	// Without passing the flag, StartupBanner must remain unset (nil).
	dir := t.TempDir()
	chdir(t, dir)
	silenceWarnings(t)
	require.NoError(t, fs.Parse(nil))
	assert.False(t, cmdArgs["misc.startup_banner"].changed())
	cfg, err := InitConfig("", cmdArgs)
	require.NoError(t, err)
	assert.Nil(t, cfg.Misc.StartupBanner)

	// Explicitly passing an empty string must override it to hide the banner.
	fsEmpty := flag.NewFlagSet(t.Name()+"-empty", flag.ContinueOnError)
	cmdArgsEmpty := ParseConfigFlag(fsEmpty)
	require.NoError(t, fsEmpty.Parse([]string{"--misc.startup_banner", ""}))
	assert.True(t, cmdArgsEmpty["misc.startup_banner"].changed())
	cfgEmpty, err := InitConfig("", cmdArgsEmpty)
	require.NoError(t, err)
	require.NotNil(t, cfgEmpty.Misc.StartupBanner)
	assert.Empty(t, *cfgEmpty.Misc.StartupBanner)

	// Passing a custom string sets StartupBanner to that text.
	fsCustom := flag.NewFlagSet(t.Name()+"-custom", flag.ContinueOnError)
	cmdArgsCustom := ParseConfigFlag(fsCustom)
	require.NoError(t, fsCustom.Parse([]string{"--misc.startup_banner", "API watcher"}))
	assert.Equal(t, "API watcher", fsCustom.Lookup("misc.startup_banner").Value.String())
	cfgCustom, err := InitConfig("", cmdArgsCustom)
	require.NoError(t, err)
	require.NotNil(t, cfgCustom.Misc.StartupBanner)
	assert.Equal(t, "API watcher", *cfgCustom.Misc.StartupBanner)

	var nilVal *optionalStringValue
	assert.Empty(t, nilVal.String())
	assert.Empty(t, (&optionalStringValue{}).String())
}

func TestConfigRuntimeArgs(t *testing.T) {
	// table driven tests
	type testCase struct {
		name  string
		args  []string
		key   string
		check func(t *testing.T, conf *Config)
	}
	testCases := []testCase{
		{
			name: "test1",
			args: []string{"--build.cmd", "go build -o ./tmp/main ."},
			key:  "build.cmd",
			check: func(t *testing.T, conf *Config) {
				assert.Equal(t, "go build -o ./tmp/main .", conf.Build.Cmd)
			},
		},
		{
			name: "tmp dir test",
			args: []string{"--tmp_dir", "test"},
			key:  "tmp_dir",
			check: func(t *testing.T, conf *Config) {
				assert.Equal(t, "test", conf.TmpDir)
			},
		},
		{
			name: "check int64",
			args: []string{"--build.kill_delay", "1000"},
			key:  "build.kill_delay",
			check: func(t *testing.T, conf *Config) {
				assert.Equal(t, time.Duration(1000), conf.Build.KillDelay)
			},
		},
		{
			name: "kill delay with units",
			args: []string{"--build.kill_delay", "1.5s"},
			key:  "build.kill_delay",
			check: func(t *testing.T, conf *Config) {
				assert.Equal(t, 1500*time.Millisecond, conf.killDelay())
			},
		},
		{
			name: "negative kill delay cannot overflow into a positive wait",
			args: []string{"--build.kill_delay=-3h"},
			key:  "build.kill_delay",
			check: func(t *testing.T, conf *Config) {
				assert.Zero(t, conf.killDelay())
			},
		},
		{
			name: "sub-millisecond kill delay",
			args: []string{"--build.kill_delay", "500us"},
			key:  "build.kill_delay",
			check: func(t *testing.T, conf *Config) {
				assert.Zero(t, conf.killDelay())
			},
		},
		{
			name: "check bool",
			args: []string{"--build.exclude_unchanged", "true"},
			key:  "build.exclude_unchanged",
			check: func(t *testing.T, conf *Config) {
				assert.True(t, conf.Build.ExcludeUnchanged)
			},
		},
		{
			name: "check exclude_regex",
			args: []string{"--build.exclude_regex", "_test.go,.html"},
			check: func(t *testing.T, conf *Config) {
				assert.Equal(t, []string{"_test.go", ".html"}, conf.Build.ExcludeRegex)
			},
		},
		{
			name: "check exclude_regex with empty string",
			args: []string{"--build.exclude_regex", ""},
			check: func(t *testing.T, conf *Config) {
				assert.Equal(t, []string{}, conf.Build.ExcludeRegex)
				t.Logf("%+v", conf.Build.ExcludeDir)
				assert.NotEqual(t, []string{}, conf.Build.ExcludeDir)
			},
		},
		{
			name: "check full_bin",
			args: []string{"--build.full_bin", "APP_ENV=dev APP_USER=air ./tmp/main"},
			check: func(t *testing.T, conf *Config) {
				want := "APP_ENV=dev APP_USER=air ./tmp/main"
				if runtime.GOOS == "windows" {
					want += ".exe"
				}
				assert.Equal(t, want, conf.Build.Bin)
			},
		},

		{
			name: "check exclude_regex patterns compiled",
			args: []string{"--build.exclude_regex", "test_pattern\\.go"},
			check: func(t *testing.T, conf *Config) {
				assert.Equal(t, []string{"test_pattern\\.go"}, conf.Build.ExcludeRegex)
				patterns, err := conf.Build.RegexCompiled()
				require.NoError(t, err)
				require.NotNil(t, patterns)
				require.Len(t, patterns, 1)
				assert.True(t, patterns[0].MatchString("test_pattern.go"), "regex should match test_pattern.go")
				assert.False(t, patterns[0].MatchString("other_file.go"), "regex shouldn't match other_file.go")
			},
		},
		{
			name: "check entrypoint flag",
			args: []string{"--build.entrypoint", "./tmp/server"},
			check: func(t *testing.T, conf *Config) {
				want := filepath.Join("tmp", "server")
				assert.True(t, strings.HasSuffix(conf.Build.Entrypoint.binary(), want), "entrypoint %s does not end with %s", conf.Build.Entrypoint.binary(), want)
			},
		},
		{
			name: "build.bin alone is honored when no config file exists",
			args: []string{"--build.bin", "tmp/server"},
			check: func(t *testing.T, conf *Config) {
				assert.Empty(t, conf.Build.Entrypoint,
					"Entrypoint should stay empty so Bin wins in runnerBin/binPath")
				want := filepath.Join("tmp", "server")
				assert.True(t, strings.HasSuffix(conf.Build.Bin, want),
					"Build.Bin = %q, want suffix %q", conf.Build.Bin, want)
				assert.True(t, strings.HasSuffix(conf.runnerBin(), want),
					"runnerBin() = %q, want suffix %q", conf.runnerBin(), want)
				assert.True(t, strings.HasSuffix(conf.binPath(), want),
					"binPath() = %q, want suffix %q", conf.binPath(), want)
			},
		},
		{
			name: "build.bin + build.cmd together (issue repro)",
			args: []string{
				"--build.cmd", "go build -o ./tmp/server ./main.go",
				"--build.bin", "tmp/server",
			},
			check: func(t *testing.T, conf *Config) {
				assert.Equal(t, "go build -o ./tmp/server ./main.go", conf.Build.Cmd)
				want := filepath.Join("tmp", "server")
				assert.True(t, strings.HasSuffix(conf.runnerBin(), want),
					"runnerBin() = %q, want suffix %q", conf.runnerBin(), want)
				assert.True(t, strings.HasSuffix(conf.binPath(), want),
					"binPath() = %q, want suffix %q", conf.binPath(), want)
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			chdir(t, dir)
			silenceWarnings(t)
			flag := flag.NewFlagSet(t.Name(), flag.ExitOnError)
			cmdArgs := ParseConfigFlag(flag)
			require.NoError(t, flag.Parse(tc.args))
			cfg, err := InitConfig("", cmdArgs)
			if err != nil {
				log.Fatal(err)
				return
			}
			tc.check(t, cfg)
		})
	}
}
