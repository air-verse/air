package runner

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestAdaptToVariousPlatformsFullBinWindows(t *testing.T) {
	if runtime.GOOS != PlatformWindows {
		t.Skip("windows-only behavior")
	}

	t.Parallel()

	tests := []struct {
		name     string
		fullBin  string
		expected string
	}{
		{
			name:     "exe already",
			fullBin:  `.\tmp\main.exe`,
			expected: `.\tmp\main.exe`,
		},
		{
			name:     "append exe",
			fullBin:  `.\tmp\main`,
			expected: `.\tmp\main.exe`,
		},
		{
			name:     "uppercase exe already",
			fullBin:  `.\tmp\main.EXE`,
			expected: `.\tmp\main.EXE`,
		},
		{
			name:     "exe with arguments",
			fullBin:  `./tmp/main.exe --flag`,
			expected: `./tmp/main.exe --flag`,
		},
		{
			name:     "powershell env prefix and arguments",
			fullBin:  `$env:APP_MSG='hi'; ./tmp/main.exe --flag`,
			expected: `$env:APP_MSG='hi'; ./tmp/main.exe --flag`,
		},
		{
			name:     "quoted path",
			fullBin:  `& "C:\my app\main.exe"`,
			expected: `& "C:\my app\main.exe"`,
		},
		{
			name:     "go run command",
			fullBin:  `go run .`,
			expected: `go run .`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &Config{
				Build: cfgBuild{
					CfgBuildCommon: CfgBuildCommon{
						FullBin: tt.fullBin,
					},
				},
			}
			adaptToVariousPlatforms(config)
			if config.Build.FullBin != tt.expected {
				t.Fatalf("expected full_bin %q, got %q", tt.expected, config.Build.FullBin)
			}
			if strings.HasPrefix(strings.ToLower(config.Build.FullBin), "start ") {
				t.Fatalf("unexpected start prefix in full_bin: %q", config.Build.FullBin)
			}
		})
	}
}

func TestKillCmdWindowsInterruptFallback(t *testing.T) {
	e := Engine{config: &Config{}}
	e.config.Log.Silent = true
	e.config.Build.SendInterrupt = true
	cmd, err := e.startCmd("Start-Sleep -Seconds 30")
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(cmd.Process.Pid))
	require.NoError(t, err)
	t.Cleanup(func() { _ = windows.CloseHandle(handle) })

	pid, err := e.killCmd(cmd)
	require.NoError(t, err)
	require.Equal(t, cmd.Process.Pid, pid)
	state, err := windows.WaitForSingleObject(handle, 0)
	require.NoError(t, err)
	require.Equal(t, uint32(windows.WAIT_OBJECT_0), state)
}

func TestStartCmdMissingPowerShell(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	e := Engine{config: &Config{}}
	cmd, err := e.startCmd("app.exe")
	require.ErrorIs(t, err, exec.ErrNotFound)
	require.Nil(t, cmd)
}

func TestNewCmdWindowsExeWarningCaseInsensitive(t *testing.T) {
	// Not parallel: captureColorOutput swaps package-level color state.
	buf := captureColorOutput(t)

	cfg := defaultConfig()
	e := Engine{config: &cfg, logger: newLogger(&cfg)}

	for _, cmd := range []string{`.\tmp\main.exe`, `.\tmp\main.EXE`, `.\tmp\main.Exe --flag`} {
		buf.Reset()
		_ = e.newCmd(cmd)
		require.Empty(t, buf.String(), "unexpected non-.exe warning for %q", cmd)
	}

	buf.Reset()
	_ = e.newCmd(`.\tmp\main`)
	require.Contains(t, buf.String(), "CMD will not recognize non .exe file for execution")
}

func TestKillCmdWindowsFallbackWhenTaskkillMissing(t *testing.T) {
	e := Engine{config: &Config{}}
	e.config.Log.Silent = true
	cmd, err := e.startCmd("Start-Sleep -Seconds 30")
	require.NoError(t, err)

	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(cmd.Process.Pid))
	require.NoError(t, err)
	t.Cleanup(func() { _ = windows.CloseHandle(handle) })

	t.Setenv("PATH", t.TempDir())

	type result struct {
		pid int
		err error
	}
	done := make(chan result, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		pid, killErr := e.killCmd(cmd)
		done <- result{pid: pid, err: killErr}
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})

	select {
	case res := <-done:
		require.ErrorIs(t, res.err, exec.ErrNotFound)
		require.Equal(t, cmd.Process.Pid, res.pid)
	case <-time.After(3 * time.Second):
		require.FailNow(t, "killCmd hung waiting for process after TASKKILL failed")
	}

	state, err := windows.WaitForSingleObject(handle, 0)
	require.NoError(t, err)
	require.Equal(t, uint32(windows.WAIT_OBJECT_0), state)
}
