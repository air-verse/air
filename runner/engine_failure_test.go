package runner

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newFailureTestEngine(t *testing.T) *Engine {
	t.Helper()
	cfg := defaultConfig()
	cfg.Root = t.TempDir()
	e, err := NewEngineWithConfig(&cfg, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = e.watcher.Close() })
	return e
}

func captureEngineLog(e *Engine, name string) *strings.Builder {
	var logs strings.Builder
	e.logger.loggers[name] = func(format string, args ...any) {
		fmt.Fprintf(&logs, format, args...)
	}
	return &logs
}

func TestNewEngineRejectsMalformedConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".air.toml")
	writeFile(t, path, "[build\n")
	e, err := NewEngine(path, nil, false)
	require.Error(t, err)
	assert.Nil(t, e)
}

func TestEnginePreCmdFailure(t *testing.T) {
	for _, stop := range []bool{true, false} {
		t.Run(fmt.Sprintf("stop_on_error=%t", stop), func(t *testing.T) {
			e := newFailureTestEngine(t)
			t.Chdir(e.config.Root)
			e.config.Build.StopOnError = stop
			e.config.Build.PreCmd = []string{"exit 1", "echo unexpected > second"}
			e.config.Build.Cmd = "echo built > built"
			e.config.Build.Bin = "exit 0"
			t.Cleanup(e.stopBin)

			e.buildRun(e.supersedeBuild())

			assert.NoFileExists(t, "second")
			if stop {
				assert.NoFileExists(t, "built")
			} else {
				assert.FileExists(t, "built")
			}
		})
	}
}

func TestEngineStopCancelsPreCmd(t *testing.T) {
	e := newFailureTestEngine(t)
	t.Chdir(e.config.Root)
	// A regular pre_cmd failure would continue into the build.
	e.config.Build.StopOnError = false
	e.config.Build.PreCmd = []string{"echo started > started; sleep 30"}
	e.config.Build.Cmd = "echo built > built"
	runnerLogs := captureEngineLog(e, "runner")
	done := make(chan struct{})
	stop := e.supersedeBuild()
	go func() {
		defer close(done)
		e.buildRun(stop)
	}()

	err := waitForCondition(t, 5*time.Second, func() bool {
		_, err := os.Stat("started")
		return err == nil
	}, "pre_cmd to start")
	e.Stop()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not interrupt pre_cmd")
	}
	require.NoError(t, err)
	assert.NotContains(t, runnerLogs.String(), "failed to execute pre_cmd")
	assert.NoFileExists(t, "built")
	assert.Nil(t, e.binStopCh)
}

func TestEngineProxyReportsBuildFailureAndRecovery(t *testing.T) {
	e := newFailureTestEngine(t)
	e.config.Build.StopOnError = true
	e.config.Proxy.Enabled = true
	e.config.Build.Cmd = "echo compile-error; exit 7"
	require.NoError(t, e.checkRunEnv())
	sub := e.proxy.stream.AddSubscriber()
	defer e.proxy.stream.Stop()

	e.buildRun(e.supersedeBuild())

	log, err := os.ReadFile(e.config.buildLogPath())
	require.NoError(t, err)
	require.Contains(t, string(log), "exit status 7")
	select {
	case msg := <-sub.msgCh:
		require.Equal(t, StreamMessageBuildFailed, msg.Type)
		failure, ok := msg.Data.(BuildFailedMsg)
		require.True(t, ok)
		assert.Equal(t, string(log), failure.Error)
		assert.Equal(t, e.config.Build.Cmd, failure.Command)
		assert.Contains(t, failure.Output, "compile-error")
	default:
		t.Fatal("missing build failure notification")
	}

	e.config.Build.Cmd = "exit 0"
	e.config.Build.Bin = "exit 0"
	t.Cleanup(e.stopBin)
	e.buildRun(e.supersedeBuild())
	select {
	case msg := <-sub.msgCh:
		assert.Equal(t, StreamMessageReload, msg.Type)
	case <-time.After(5 * time.Second):
		t.Fatal("missing reload after a successful rebuild")
	}
}

func TestEngineCommandStartFailure(t *testing.T) {
	e := newFailureTestEngine(t)
	// An embedded NUL cannot be passed to the shell as an argument.
	const invalid = "echo\x00invalid"
	e.config.Build.Cmd = invalid
	e.config.Build.StopOnError = true
	for _, capture := range []bool{true, false} {
		e.config.Proxy.Enabled = capture
		output, err := e.building(nil)
		require.Error(t, err)
		assert.Empty(t, output)
	}

	logs := captureEngineLog(e, "main")
	e.config.Build.Bin = invalid
	require.NoError(t, e.runBin())
	assert.Contains(t, logs.String(), "failed to start")
	assert.Nil(t, e.binStopCh)
}

func TestEngineStopBinFailure(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(fmt.Sprintf("timeout=%t", timeout), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := defaultConfig()
				exiter := &testExiter{t: t, expectCode: 7}
				shutdown := make(chan chan int, 1)
				e := &Engine{config: &cfg, exiter: exiter, binStopCh: shutdown}
				if !timeout {
					go func() {
						result := <-shutdown
						result <- 7
					}()
				}

				start := time.Now()
				e.stopBin()

				assert.Nil(t, e.binStopCh)
				assert.Equal(t, !timeout, exiter.called)
				if timeout {
					assert.Equal(t, cfg.stopBinTimeout(), time.Since(start))
				}
			})
		})
	}
}

func TestEngineEnvReloadAfterParseError(t *testing.T) {
	e := newFailureTestEngine(t)
	const key = "AIR_TEST_ENGINE_RELOAD"
	t.Setenv(key, "")
	require.NoError(t, os.Unsetenv(key))
	path := filepath.Join(e.config.Root, ".env")
	e.config.EnvFiles = []string{".env.local", path}
	writeFile(t, path, key+"=original\n")
	e.loadEnvFile()
	require.Equal(t, "original", os.Getenv(key))

	writeFile(t, path, key+"=\"unfinished\n")
	e.loadEnvFile()
	assert.Equal(t, "original", os.Getenv(key))

	require.NoError(t, os.Remove(path))
	e.loadEnvFile()
	_, exists := os.LookupEnv(key)
	assert.False(t, exists, "removing the file should still unload its keys")
}

func TestEngineEnvParseErrorHidesFileContents(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{"bad key name", "BAD-KEY=fake-secret-1\nOTHER=fake-secret-2\n"},
		{"unterminated quote", "TOKEN=\"fake-secret-1\nOTHER=fake-secret-2\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newFailureTestEngine(t)
			logs := captureEngineLog(e, "runner")
			path := filepath.Join(e.config.Root, ".env")
			e.config.EnvFiles = []string{path}
			writeFile(t, path, tt.content)

			e.loadEnvFile()

			assert.Equal(t, fmt.Sprintf("failed to parse env file %q: invalid syntax", path), logs.String())
			assert.NotContains(t, logs.String(), "fake-secret")
		})
	}
}

func TestEngineEnvReadErrorKeepsDetail(t *testing.T) {
	e := newFailureTestEngine(t)
	logs := captureEngineLog(e, "runner")
	// A directory opens fine but cannot be read.
	e.config.EnvFiles = []string{e.config.Root}

	e.loadEnvFile()

	assert.Contains(t, logs.String(), "failed to parse env file")
	assert.NotContains(t, logs.String(), "invalid syntax")
}

func TestEngineRejectsDanglingTmpDir(t *testing.T) {
	e := newFailureTestEngine(t)
	target := filepath.Join(e.config.Root, "missing")
	if err := os.Symlink(target, e.config.tmpPath()); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	require.Error(t, e.checkRunEnv())
	assert.NoDirExists(t, target)
}

func TestEngineWatchStartupErrors(t *testing.T) {
	cfg := defaultConfig()
	cfg.Root = filepath.Join(t.TempDir(), "project")
	w := &recordingTestWatcher{}
	e := &Engine{config: &cfg, logger: newLogger(&cfg), watcher: w, watcherStopCh: make(chan bool)}
	defer close(e.watcherStopCh)
	require.ErrorIs(t, e.watchConfiguredDirs(), os.ErrNotExist)

	require.NoError(t, os.MkdirAll(cfg.testDataPath(), 0o755))
	cfg.Build.extraIncludeDirs = []string{"", filepath.Join(t.TempDir(), "missing"), cfg.Root}
	require.NoError(t, e.watchConfiguredDirs())
	assert.Equal(t, []string{cfg.Root}, w.added)
}

func TestEngineWatchExplicitFileFailure(t *testing.T) {
	cfg := defaultConfig()
	cfg.Root = t.TempDir()
	cfg.Build.IncludeFile = []string{"go.mod"}
	path := filepath.Join(cfg.Root, "go.mod")
	writeFile(t, path, "module example.com/app\n")
	e := &Engine{
		config:        &cfg,
		logger:        newLogger(&cfg),
		watcher:       failingFileWatcher{path: path},
		watcherStopCh: make(chan bool),
	}
	defer close(e.watcherStopCh)
	require.ErrorIs(t, e.watchConfiguredDirs(), os.ErrPermission)
}

type engineErrorWatcher struct {
	failingFileWatcher
	events chan fsnotify.Event
	errors chan error
}

func (w *engineErrorWatcher) Events() <-chan fsnotify.Event { return w.events }
func (w *engineErrorWatcher) Errors() <-chan error          { return w.errors }
func (w *engineErrorWatcher) Close() error                  { return os.ErrClosed }

func TestEngineWatchContinuesAfterErrors(t *testing.T) {
	cfg := defaultConfig()
	cfg.Root = t.TempDir()
	cfg.Build.IncludeFile = []string{"go.mod"}
	deleted := filepath.Join(cfg.Root, "go.mod")
	synctest.Test(t, func(t *testing.T) {
		w := &engineErrorWatcher{
			failingFileWatcher: failingFileWatcher{path: deleted},
			events:             make(chan fsnotify.Event),
			errors:             make(chan error),
		}
		e := &Engine{
			config:        &cfg,
			logger:        newLogger(&cfg),
			watcher:       w,
			eventCh:       make(chan buildEvent, 2),
			watcherStopCh: make(chan bool),
		}
		defer close(e.watcherStopCh)
		logs := captureEngineLog(e, "watcher")
		require.NoError(t, e.watchConfiguredDirs())
		w.errors <- fsnotify.ErrEventOverflow
		w.events <- fsnotify.Event{Name: deleted, Op: fsnotify.Remove}
		// The file never returns. Other edits must still reach the build queue.
		changed := filepath.Join(cfg.Root, "main.go")
		w.events <- fsnotify.Event{Name: changed, Op: fsnotify.Write}
		require.Equal(t, deleted, (<-e.eventCh).filename)
		require.Equal(t, changed, (<-e.eventCh).filename)
		// Advance the virtual clock beyond the entire retry backoff.
		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Contains(t, logs.String(), fsnotify.ErrEventOverflow.Error())
		assert.Contains(t, logs.String(), "failed to rewatch "+deleted)
	})
}

func TestEngineWatchNewDirErrors(t *testing.T) {
	cfg := defaultConfig()
	cfg.Root = t.TempDir()
	blocked := filepath.Join(cfg.Root, "blocked")
	require.NoError(t, os.Mkdir(blocked, 0o755))
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{
			config:        &cfg,
			logger:        newLogger(&cfg),
			watcher:       failingFileWatcher{path: blocked},
			watcherStopCh: make(chan bool),
			eventCh:       make(chan buildEvent, 1),
		}
		defer close(e.watcherStopCh)
		logs := captureEngineLog(e, "watcher")
		for _, dir := range []string{cfg.tmpPath(), cfg.testDataPath(), filepath.Join(cfg.Root, ".git"), blocked} {
			writeFile(t, filepath.Join(dir, "main.go"), "package main")
			e.watchNewDir(fsnotify.Event{Name: dir, Op: fsnotify.Create})
		}
		synctest.Wait()
		assert.Contains(t, logs.String(), os.ErrPermission.Error())
		assert.Empty(t, e.eventCh, "ignored and unwatched directories must not trigger builds")
	})
}

func TestCleanOnExitKeepsProject(t *testing.T) {
	tests := []struct {
		name    string
		tmpDir  func(t *testing.T, parent, root, cwd string) string
		removed bool
	}{
		{name: "project root", tmpDir: func(_ *testing.T, _, _, _ string) string { return "." }},
		{name: "parent", tmpDir: func(_ *testing.T, _, _, _ string) string { return ".." }},
		{name: "absolute project root", tmpDir: func(_ *testing.T, _, root, _ string) string { return root }},
		{name: "working directory", tmpDir: func(_ *testing.T, _, _, cwd string) string { return cwd }},
		{name: "symlinked parent", tmpDir: func(t *testing.T, parent, _, cwd string) string {
			link := filepath.Join(cwd, "link")
			if err := os.Symlink(parent, link); err != nil {
				t.Skipf("cannot create symlink: %v", err)
			}
			return filepath.Join(link, "project")
		}},
		{name: "subdirectory", tmpDir: func(_ *testing.T, _, _, _ string) string { return "tmp" }, removed: true},
		{name: "outside project", tmpDir: func(_ *testing.T, parent, _, _ string) string { return filepath.Join(parent, "build") }, removed: true},
		{name: "symlink to another directory", tmpDir: func(t *testing.T, _, root, cwd string) string {
			if err := os.Symlink(cwd, filepath.Join(root, "link")); err != nil {
				t.Skipf("cannot create symlink: %v", err)
			}
			return "link"
		}, removed: true},
		{name: "trailing separator", tmpDir: func(_ *testing.T, parent, _, _ string) string {
			return filepath.Join(parent, "build") + string(filepath.Separator)
		}, removed: true},
		{name: "missing parent", tmpDir: func(_ *testing.T, _, _, _ string) string { return filepath.Join("missing", "tmp") }, removed: true},
		{name: "missing", tmpDir: func(_ *testing.T, _, _, _ string) string { return "missing" }, removed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newFailureTestEngine(t)
			parent := filepath.Join(t.TempDir(), "parent")
			root := filepath.Join(parent, "project")
			cwd := t.TempDir()
			source := filepath.Join(root, "main.go")
			cwdFile := filepath.Join(cwd, "keep")
			for _, f := range []string{source, cwdFile, filepath.Join(root, "tmp", "main"), filepath.Join(parent, "build", "main")} {
				writeFile(t, f, "data")
			}
			t.Chdir(cwd)
			e.config.Root = root
			e.config.TmpDir = tt.tmpDir(t, parent, root, cwd)
			e.config.Misc.CleanOnExit = true
			logs := captureEngineLog(e, "main")

			e.cleanup()

			assert.FileExists(t, source)
			assert.FileExists(t, cwdFile)
			if tt.removed {
				_, err := os.Lstat(e.config.tmpPath())
				require.ErrorIs(t, err, os.ErrNotExist)
				assert.NotContains(t, logs.String(), "not deleting")
				assert.NotContains(t, logs.String(), "failed to delete")
			} else {
				assert.DirExists(t, e.config.tmpPath())
				assert.Contains(t, logs.String(), "not deleting")
			}
		})
	}
}

func TestCleanOnExitWithReplacedRoot(t *testing.T) {
	for _, tmpDir := range []string{".", ".."} {
		t.Run(tmpDir, func(t *testing.T) {
			e := newFailureTestEngine(t)
			t.Chdir(t.TempDir())
			team := filepath.Join(t.TempDir(), "team")
			root := filepath.Join(team, "app")
			moved := filepath.Join(team, "app.old")
			writeFile(t, filepath.Join(root, "main.go"), "data")
			e.config.Root = root
			e.config.TmpDir = tmpDir
			e.config.Misc.CleanOnExit = true
			logs := captureEngineLog(e, "main")

			// The project is swapped for a symlink to another directory while air runs.
			require.NoError(t, os.Rename(root, moved))
			if err := os.Symlink(t.TempDir(), root); err != nil {
				t.Skipf("cannot create symlink: %v", err)
			}
			e.cleanup()

			assert.FileExists(t, filepath.Join(moved, "main.go"))
			_, err := os.Lstat(root)
			require.NoError(t, err, "the symlink should be kept")
			assert.Contains(t, logs.String(), "not deleting")
		})
	}
}

func TestCleanOnExitIgnoresSymlinkSwap(t *testing.T) {
	// name exists under both directories the symlink points to in turn.
	for _, name := range []string{"app", "team"} {
		t.Run(name, func(t *testing.T) {
			e := newFailureTestEngine(t)
			t.Chdir(t.TempDir())
			sandbox, scratch := t.TempDir(), t.TempDir()
			root := filepath.Join(sandbox, "team", "app")
			source := filepath.Join(root, "main.go")
			sibling := filepath.Join(sandbox, "team", "sibling", "main.go")
			writeFile(t, source, "data")
			writeFile(t, sibling, "data")
			writeFile(t, filepath.Join(scratch, name, "main"), "data")
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(scratch, link); err != nil {
				t.Skipf("cannot create symlink: %v", err)
			}
			e.config.Root = root
			e.config.TmpDir = filepath.Join(link, name)
			e.config.Misc.CleanOnExit = true
			swapped := false
			// "deleting" is logged after the check and before the deletion.
			e.logger.loggers["main"] = func(format string, _ ...any) {
				if strings.HasPrefix(format, "deleting") {
					swapped = true
					assert.NoError(t, os.Remove(link))
					target := filepath.Join(sandbox, "team")
					if name == "team" {
						target = sandbox
					}
					assert.NoError(t, os.Symlink(target, link))
				}
			}

			e.cleanup()

			assert.True(t, swapped)
			assert.FileExists(t, source)
			assert.FileExists(t, sibling)
			assert.NoDirExists(t, filepath.Join(scratch, name))
		})
	}
}

func TestCleanOnExitKeepsTmpDirWhenCheckFails(t *testing.T) {
	tests := []struct {
		name string
		// lose moves the project into tmpDir, out of air's sight.
		lose func(t *testing.T, e *Engine, project, tmpDir string)
	}{
		{name: "missing root", lose: func(t *testing.T, e *Engine, project, tmpDir string) {
			e.config.Root = project
			require.NoError(t, os.Rename(project, filepath.Join(tmpDir, "project")))
		}},
		{name: "missing working directory", lose: func(t *testing.T, _ *Engine, project, tmpDir string) {
			if runtime.GOOS == PlatformWindows {
				t.Skip("the working directory cannot be removed on Windows")
			}
			require.NoError(t, os.Rename(project, filepath.Join(tmpDir, "project")))
			gone := filepath.Join(t.TempDir(), "gone")
			require.NoError(t, os.Mkdir(gone, 0o755))
			t.Chdir(gone)
			require.NoError(t, os.Remove(gone))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newFailureTestEngine(t)
			t.Chdir(t.TempDir())
			project := filepath.Join(t.TempDir(), "project")
			writeFile(t, filepath.Join(project, "main.go"), "data")
			e.config.TmpDir = t.TempDir()
			e.config.Misc.CleanOnExit = true
			logs := captureEngineLog(e, "main")

			tt.lose(t, e, project, e.config.TmpDir)
			e.cleanup()

			assert.FileExists(t, filepath.Join(e.config.TmpDir, "project", "main.go"))
			assert.Contains(t, logs.String(), "not deleting")
		})
	}
}

func TestCleanOnExitWithRelativeRoot(t *testing.T) {
	e := newFailureTestEngine(t)
	t.Chdir(t.TempDir())
	writeFile(t, "main.go", "data")
	writeFile(t, filepath.Join("tmp", "main"), "data")
	e.config.Root = "."
	e.config.Misc.CleanOnExit = true

	e.cleanup()

	assert.NoDirExists(t, "tmp")
	assert.FileExists(t, "main.go")
}

func TestCleanOnExitLogsDeleteError(t *testing.T) {
	e := newFailureTestEngine(t)
	// os.RemoveAll rejects paths ending in a dot on every platform.
	e.config.TmpDir = t.TempDir() + string(filepath.Separator) + "."
	e.config.Misc.CleanOnExit = true
	logs := captureEngineLog(e, "main")

	e.cleanup()

	assert.Contains(t, logs.String(), "failed to delete tmp dir")
}

func TestOpenParentRejectsFilesystemRoot(t *testing.T) {
	root := filepath.VolumeName(t.TempDir()) + string(filepath.Separator)
	_, _, err := openParent(root)
	require.ErrorContains(t, err, "is a filesystem root")
}

func TestEngineCleanupAfterErrors(t *testing.T) {
	cfg := defaultConfig()
	cfg.Root = t.TempDir()
	t.Chdir(cfg.Root)
	cfg.Proxy.Enabled = true
	cfg.Misc.CleanOnExit = true
	cfg.Build.PostCmd = []string{"exit 1", "echo unexpected > second"}
	e := &Engine{
		config:  &cfg,
		logger:  newLogger(&cfg),
		watcher: &engineErrorWatcher{},
		proxy:   NewProxy(&cfg.Proxy),
		exitCh:  make(chan bool),
	}
	e.running.Store(true)
	sub := e.proxy.stream.AddSubscriber()
	writeFile(t, filepath.Join(cfg.tmpPath(), "app"), "binary")
	logs := captureEngineLog(e, "main")
	runnerLogs := captureEngineLog(e, "runner")

	e.Stop()
	e.cleanup()

	assert.NoFileExists(t, "second")
	assert.Contains(t, runnerLogs.String(), "failed to execute post_cmd")
	assert.Contains(t, logs.String(), "failed to close watcher")
	assert.NoDirExists(t, cfg.tmpPath())
	assert.False(t, e.running.Load())
	select {
	case _, ok := <-sub.msgCh:
		assert.False(t, ok)
	default:
		t.Fatal("proxy subscriber still connected")
	}
	select {
	case <-e.exitCh:
	default:
		t.Fatal("failed post_cmd prevented shutdown")
	}
}

func TestMissingRootIsLogged(t *testing.T) {
	for _, mainOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("main_only=%t", mainOnly), func(t *testing.T) {
			e := newFailureTestEngine(t)
			dir := t.TempDir()
			e.config.Root = filepath.Join(dir, "missing")
			// A tmp_dir under root would create the root before it is checked.
			e.config.TmpDir = filepath.Join(dir, "tmp")
			e.config.Log.MainOnly = mainOnly
			logs := captureEngineLog(e, "main")

			require.NoError(t, e.checkRunEnv())
			require.ErrorIs(t, e.watchConfiguredDirs(), os.ErrNotExist)

			assert.Contains(t, logs.String(), "failed to watch "+e.config.Root)
		})
	}
}

func TestEngineChecksumScanFailureIsLogged(t *testing.T) {
	cfg := defaultConfig()
	cfg.Root = t.TempDir()
	cfg.Build.ExcludeUnchanged = true
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{
			config:        &cfg,
			logger:        newLogger(&cfg),
			watcher:       &recordingTestWatcher{},
			watcherStopCh: make(chan bool),
		}
		defer close(e.watcherStopCh)
		logs := captureEngineLog(e, "watcher")
		// The directory disappears between being watched and being scanned.
		require.NoError(t, e.watchPath(filepath.Join(cfg.Root, "gone"), &sync.Map{}))
		synctest.Wait()
		assert.Contains(t, logs.String(), "error building checksum cache")
	})
}

func TestEngineChecksumScanSkipsSymlinkedFile(t *testing.T) {
	e := newFailureTestEngine(t)
	e.config.Build.FollowSymlink = true
	target := filepath.Join(t.TempDir(), "target.go")
	writeFile(t, target, "package target\n")
	link := filepath.Join(e.config.Root, "a_link.go")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	regular := filepath.Join(e.config.Root, "main.go")
	writeFile(t, regular, "package main\n")
	registered := &sync.Map{}

	require.NoError(t, e.cacheFileChecksums(e.config.Root, registered))

	_, watched := registered.Load(target)
	assert.False(t, watched, "only symlinked directories are followed")
	assert.NotContains(t, e.fileChecksums.m, link)
	assert.Contains(t, e.fileChecksums.m, regular)
}

func TestEngineQueueFileEventDoesNotBlock(t *testing.T) {
	e := newFailureTestEngine(t)
	e.config.Build.Rules = []cfgRule{{Name: "templ", IncludeExt: []string{"templ"}}}
	e.ruleEventChs = []chan string{make(chan string, 1)}
	rulePath := filepath.Join(e.config.Root, "page.templ")
	e.queueFileEvent(rulePath, false, false)
	e.queueFileEvent(rulePath, false, false)
	assert.Len(t, e.ruleEventChs[0], 1, "a full queue already has a run pending")

	// Nothing reads build events once air is exiting.
	e.eventCh = make(chan buildEvent)
	close(e.exitCh)
	e.queueFileEvent(filepath.Join(e.config.Root, "main.go"), false, false)
}

func TestEngineRemovedDirUnwatchFailure(t *testing.T) {
	e := newFailureTestEngine(t)
	logs := captureEngineLog(e, "watcher")
	dir := filepath.Join(e.config.Root, "gone")

	e.watchNewDir(fsnotify.Event{Name: dir, Op: fsnotify.Remove})

	assert.Contains(t, logs.String(), "failed to stop watching "+dir)
}

func TestEngineClearsScreenOnRebuild(t *testing.T) {
	for keepScroll, want := range map[bool]string{true: "\033[2J", false: "\033c"} {
		t.Run(fmt.Sprintf("keep_scroll=%t", keepScroll), func(t *testing.T) {
			e := newFailureTestEngine(t)
			e.config.Build.Cmd = "exit 0"
			e.config.Build.Bin = "exit 0"
			e.config.Build.Delay = 1
			e.config.Screen.ClearOnRebuild = true
			e.config.Screen.KeepScroll = keepScroll
			var changed []string
			e.logger.loggers["main"] = func(format string, args ...any) {
				if format == "%s has changed" {
					changed = append(changed, fmt.Sprint(args...))
					close(e.exitCh)
				}
			}
			stdout, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
			require.NoError(t, err)
			defer stdout.Close()
			original := os.Stdout
			os.Stdout = stdout
			defer func() { os.Stdout = original }()

			e.eventCh <- buildEvent{filename: filepath.Join(e.config.Root, "notes.ignored")}
			e.eventCh <- buildEvent{filename: filepath.Join(e.config.Root, "main.go")}
			e.start()
			e.cleanup()

			assert.Equal(t, []string{"main.go"}, changed)
			output, err := os.ReadFile(stdout.Name())
			require.NoError(t, err)
			assert.Equal(t, want, string(output))
		})
	}
}

func TestEngineEnvOpenErrorSkipsFile(t *testing.T) {
	e := newFailureTestEngine(t)
	const key = "AIR_TEST_ENGINE_AFTER_OPEN_ERROR"
	t.Setenv(key, "")
	require.NoError(t, os.Unsetenv(key))
	logs := captureEngineLog(e, "runner")
	writeFile(t, filepath.Join(e.config.Root, ".env"), key+"=loaded\n")
	// A NUL is invalid in a path on every platform.
	e.config.EnvFiles = []string{"bad\x00name", ".env"}

	e.loadEnvFile()

	assert.Contains(t, logs.String(), "failed to open env file")
	assert.Equal(t, "loaded", os.Getenv(key))
}

func TestEngineEnvRejectedKeyIsLogged(t *testing.T) {
	e := newFailureTestEngine(t)
	logs := captureEngineLog(e, "runner")
	e.config.EnvFiles = []string{".env"}
	writeFile(t, filepath.Join(e.config.Root, ".env"), "=value\n")
	// Only Windows reports an error when unsetting an invalid key.
	e.loadedEnv = map[string]string{"AIR_TEST\x00": "value"}

	e.loadEnvFile()

	assert.Contains(t, logs.String(), `failed to set env key ""`)
	assert.Equal(t, runtime.GOOS == PlatformWindows, strings.Contains(logs.String(), "failed to restore env key"))
}

func TestEngineBuildSupersededAfterFailure(t *testing.T) {
	e := newFailureTestEngine(t)
	e.config.Build.StopOnError = false
	e.config.Build.Cmd = "exit 1"
	e.config.Build.Bin = "exit 0"
	t.Cleanup(e.stopBin)
	runnerLogs := captureEngineLog(e, "runner")
	stopCh := make(chan struct{})
	// A newer build arrives while this one reports its failure.
	e.logger.loggers["build"] = func(format string, _ ...any) {
		if strings.HasPrefix(format, "failed to build") {
			close(stopCh)
		}
	}

	e.buildRun(stopCh)

	assert.NotContains(t, runnerLogs.String(), "running...")
}

func TestRemovePartialBinFailure(t *testing.T) {
	if runtime.GOOS == PlatformWindows || os.Geteuid() == 0 {
		t.Skip("needs directory permissions that block deletion")
	}
	cfg := defaultConfig()
	cfg.Root = t.TempDir()
	dir := filepath.Join(cfg.Root, "tmp")
	bin := filepath.Join(dir, "main.exe")
	writeFile(t, bin, "partial")
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{config: &cfg, logger: newLogger(&cfg)}
		logs := captureEngineLog(e, "build")

		e.removePartialBin(filepath.Join(dir, "missing.exe"), nil)
		assert.Empty(t, logs.String())

		start := time.Now()
		e.removePartialBin(bin, nil)
		assert.Contains(t, logs.String(), "failed to remove partial")
		assert.Greater(t, time.Since(start), partialBinRemoveTimeout)
	})
}

func TestKillOnStopLogsKillFailure(t *testing.T) {
	e := newFailureTestEngine(t)
	e.debugMode = true
	failed := make(chan struct{})
	e.logger.loggers["main"] = func(format string, _ ...any) {
		if strings.HasPrefix(format, "failed to kill PID") {
			close(failed)
		}
	}
	// The command is already gone when the cancellation arrives.
	cmd := e.newCmd("exit 0")
	require.NoError(t, cmd.Run())
	stopCh := make(chan struct{})
	close(stopCh)

	exited := e.killOnStop(cmd, stopCh)
	defer exited()

	select {
	case <-failed:
	case <-time.After(10 * time.Second):
		t.Fatal("kill failure was not logged")
	}
}

func TestStopBinExitsAfterKillFailure(t *testing.T) {
	if runtime.GOOS == PlatformWindows {
		t.Skip("processes are not signaled on Windows")
	}
	e := newFailureTestEngine(t)
	exiter := &testExiter{t: t, expectCode: 1}
	e.exiter = exiter
	e.config.Build.Bin = "exec sleep 30"
	signaled := e.newCmd("kill -9 $$")
	require.Error(t, signaled.Run())

	require.NoError(t, e.runBinWithKill(func(cmd *exec.Cmd) (int, error) {
		pid, err := e.killCmd(cmd)
		assert.NoError(t, err)
		cmd.ProcessState = signaled.ProcessState
		return pid, errors.New("descendant survived")
	}))
	e.stopBin()

	assert.True(t, exiter.called)
}

// closeErrorListener accepts no connections and fails to close.
type closeErrorListener struct {
	accepting chan struct{}
	closed    chan struct{}
}

func (l *closeErrorListener) Accept() (net.Conn, error) {
	close(l.accepting)
	<-l.closed
	return nil, net.ErrClosed
}

func (l *closeErrorListener) Close() error {
	close(l.closed)
	return os.ErrPermission
}

func (l *closeErrorListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestEngineCleanupContinuesAfterProxyStopFailure(t *testing.T) {
	e := newFailureTestEngine(t)
	e.config.Proxy.Enabled = true
	logs := captureEngineLog(e, "main")
	listener := &closeErrorListener{accepting: make(chan struct{}), closed: make(chan struct{})}
	go func() { _ = e.proxy.server.Serve(listener) }()
	<-listener.accepting
	e.running.Store(true)

	e.cleanup()

	assert.Contains(t, logs.String(), "failed to stop proxy")
	assert.False(t, e.running.Load())
}
