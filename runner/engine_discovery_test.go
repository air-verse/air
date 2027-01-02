package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/air-verse/air/internal/filenotify"
	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/require"
)

func TestWatchNewDirRoutesDiscoveredFiles(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "incoming")
	require.NoError(t, os.Mkdir(dir, 0o755))

	cfg := defaultConfig()
	cfg.Root = root
	cfg.Build.IncludeExt = []string{"go"}
	cfg.Build.ExcludeFile = []string{filepath.Join("incoming", "excluded.go")}
	cfg.Build.regexCompiled = []*regexp.Regexp{regexp.MustCompile(`_generated\.go$`)}
	cfg.Build.Rules = []cfgRule{{
		Cmd:         "unused",
		IncludeFile: []string{"incoming/rule.go"},
	}}
	require.NoError(t, cfg.Build.normalizeRules(root))

	for _, name := range []string{"a_generated.go", "excluded.go", "notes.txt", "rule.go", "z_build.go"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o644))
	}

	e := &Engine{
		config:        &cfg,
		logger:        newLogger(&cfg),
		watcher:       discoveryTestWatcher{},
		eventCh:       make(chan buildEvent, 5),
		ruleEventChs:  []chan string{make(chan string, 5)},
		watcherStopCh: make(chan bool),
	}
	t.Cleanup(func() { close(e.watcherStopCh) })

	e.watchNewDir(fsnotify.Event{Name: dir, Op: fsnotify.Create})

	// filepath.Walk visits files in lexical order. The last file marks
	// completion of discovery, so earlier queue writes can be checked
	// without waiting for an arbitrary quiet period.
	select {
	case event := <-e.eventCh:
		require.Equal(t, buildEvent{filename: filepath.Join(dir, "z_build.go"), discovered: true}, event)
	case <-time.After(5 * time.Second):
		t.Fatal("new directory did not queue the discovered Go file")
	}

	select {
	case path := <-e.ruleEventChs[0]:
		require.Equal(t, filepath.Join(dir, "rule.go"), path)
	default:
		t.Fatal("new directory did not queue the rule-matched file")
	}
	require.Empty(t, e.eventCh)
	require.Empty(t, e.ruleEventChs[0])
}

// A new directory can get more files and directories right before it is watched.
// No event reports them, so the walk has to find them after it has added the watch.
func TestWatchNewDirFindsWhatIsAddedBeforeTheWatch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new")
	require.NoError(t, os.Mkdir(dir, 0o755))
	sub := filepath.Join(dir, "sub")
	path := filepath.Join(sub, "late.go")

	cfg := defaultConfig()
	cfg.Root = filepath.Dir(dir)
	cfg.Build.IncludeExt = []string{"go"}

	w := &recordingTestWatcher{onAdd: func(name string) {
		if name == dir {
			writeFile(t, path, "package late\n")
		}
	}}
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{
			config:        &cfg,
			logger:        newLogger(&cfg),
			watcher:       w,
			eventCh:       make(chan buildEvent, 1),
			watcherStopCh: make(chan bool),
		}
		defer close(e.watcherStopCh)
		e.watchNewDir(fsnotify.Event{Name: dir, Op: fsnotify.Create})
		synctest.Wait()
		require.Equal(t, []string{dir, sub}, w.added)
		require.Len(t, e.eventCh, 1)
		require.Equal(t, buildEvent{filename: path, discovered: true}, <-e.eventCh)
	})
}

// A directory that is moved away only reports its own name, and so does a deleted one when
// polling. Its files must still be queued.
func TestGoneDirQueuesItsFiles(t *testing.T) {
	native := func(t *testing.T) filenotify.FileWatcher {
		w, err := filenotify.NewEventWatcher()
		require.NoError(t, err)
		return w
	}
	polling := func(*testing.T) filenotify.FileWatcher {
		return filenotify.NewPollingWatcher(10 * time.Millisecond)
	}
	moveOut := func(dir string) error {
		return os.Rename(dir, filepath.Join(filepath.Dir(dir), "..", filepath.Base(dir)))
	}
	hide := func(dir string) error {
		return os.Rename(dir, filepath.Join(filepath.Dir(dir), "."+filepath.Base(dir)))
	}

	for _, tc := range []struct {
		name    string
		watcher func(*testing.T) filenotify.FileWatcher
		remove  func(string) error
	}{
		{"moved out", native, moveOut},
		{"moved out when polling", polling, moveOut},
		{"hidden", native, hide},
		{"hidden when polling", polling, hide},
		{"deleted when polling", polling, os.RemoveAll},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			root := filepath.Join(base, "app")
			pkg := filepath.Join(root, "pkg")
			docs := filepath.Join(root, "docs")
			sub := filepath.Join(pkg, "sub")
			if runtime.GOOS == "windows" {
				// Windows cannot move a directory while its subdirectories are watched.
				sub = pkg
			}
			file := filepath.Join(sub, "old.go")
			added := filepath.Join(sub, "new.go")
			ruleFile := filepath.Join(pkg, "api.proto")
			ignored := filepath.Join(pkg, "old_test.go")
			for _, path := range []string{file, ruleFile, ignored, filepath.Join(docs, "notes.txt")} {
				writeFile(t, path, "")
			}

			cfg := defaultConfig()
			cfg.Root = root
			cfg.Build.IncludeExt = []string{"go"}
			cfg.Build.regexCompiled = []*regexp.Regexp{regexp.MustCompile(`_test\.go$`)}
			cfg.Build.Rules = []cfgRule{{Cmd: "unused", IncludeExt: []string{"proto"}}}
			require.NoError(t, cfg.Build.normalizeRules(root))
			e := &Engine{
				config:        &cfg,
				logger:        newLogger(&cfg),
				watcher:       tc.watcher(t),
				eventCh:       make(chan buildEvent, 20),
				ruleEventChs:  []chan string{make(chan string, 20)},
				watcherStopCh: make(chan bool),
			}
			t.Cleanup(func() {
				close(e.watcherStopCh)
				require.NoError(t, e.watcher.Close())
			})
			require.NoError(t, e.watchTree(root, nil))

			remove := func(dir string) {
				t.Helper()
				// Windows refuses this while the poller is reading the directory.
				require.Eventually(t, func() bool { return tc.remove(dir) == nil }, 5*time.Second, 10*time.Millisecond)
			}
			// queued returns the files queued until want is among them.
			queued := func(want string) map[string]bool {
				t.Helper()
				files := map[string]bool{}
				for !files[want] {
					select {
					case event := <-e.eventCh:
						files[event.filename] = true
					case <-time.After(5 * time.Second):
						t.Fatalf("%s was not queued, only %v", want, files)
					}
				}
				return files
			}

			// Neither the test file nor docs starts a build. The new file shows that air is done
			// with both of them.
			require.NoError(t, os.Remove(ignored))
			remove(docs)
			time.Sleep(200 * time.Millisecond)
			writeFile(t, added, "package sub\n")
			require.Equal(t, map[string]bool{added: true}, queued(added))
			time.Sleep(200 * time.Millisecond)
			for len(e.eventCh) > 0 {
				<-e.eventCh
			}

			remove(pkg)
			first := queued(file)
			if !first[added] {
				queued(added)
			}
			require.Eventually(t, func() bool { return len(e.ruleEventChs[0]) > 0 }, 5*time.Second, 10*time.Millisecond)
			require.Equal(t, ruleFile, <-e.ruleEventChs[0])
		})
	}
}

func TestWatchTreeHiddenRootDirectory(t *testing.T) {
	// The project folder itself is dot-named, as in ~/.myproject.
	root := filepath.Join(t.TempDir(), ".myproject")
	for _, dir := range []string{
		"pkg",
		filepath.Join("pkg", ".cache"),
		".git",
		".idea",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o755))
	}

	cfg := defaultConfig()
	cfg.Root = root
	cfg.Build.IncludeExt = []string{"go"}

	w := &recordingTestWatcher{}
	e := &Engine{
		config:        &cfg,
		logger:        newLogger(&cfg),
		watcher:       w,
		watcherStopCh: make(chan bool),
	}
	t.Cleanup(func() { close(e.watcherStopCh) })

	require.NoError(t, e.watchTree(root, nil))

	// The root and its normal subfolders are watched. Hidden folders below the
	// root stay excluded, including nested ones.
	require.ElementsMatch(t, []string{root, filepath.Join(root, "pkg")}, w.added)
}

func TestWatchConfiguredDirsSymlinkCycle(t *testing.T) {
	for _, tc := range []struct {
		root string
		self bool
	}{
		{root: "app"},
		{root: ".myproject", self: true},
	} {
		t.Run(tc.root, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			root := filepath.Join(base, tc.root)
			require.NoError(t, os.Mkdir(root, 0o755))
			want := []string{root}
			target := root
			if !tc.self {
				target = filepath.Join(base, ".shared")
				require.NoError(t, os.Mkdir(target, 0o755))
				if err := os.Symlink(target, filepath.Join(root, "shared")); err != nil {
					t.Skipf("cannot create symlink: %v", err)
				}
				want = append(want, target)
			}
			if err := os.Symlink(root, filepath.Join(target, "back")); err != nil {
				t.Skipf("cannot create symlink: %v", err)
			}
			// The checksum walk must continue past the link back to the root.
			file := filepath.Join(target, "main.go")
			writeFile(t, file, "package main\n")

			cfg := defaultConfig()
			cfg.Root = root
			cfg.Build.FollowSymlink = true
			cfg.Build.ExcludeUnchanged = true
			cfg.Log.Silent = true
			synctest.Test(t, func(t *testing.T) {
				w := &uniqueAddTestWatcher{}
				e := &Engine{
					config:        &cfg,
					watcher:       w,
					watcherStopCh: make(chan bool),
					fileChecksums: &checksumMap{m: make(map[string]string)},
				}
				defer close(e.watcherStopCh)
				require.NoError(t, e.watchConfiguredDirs())
				synctest.Wait()
				require.ElementsMatch(t, want, w.added)
				require.Contains(t, e.fileChecksums.m, file)
			})
		})
	}
}

// A rule's include_dir inside the root is registered by the root walk. Walking it again as a
// rule target must not Add it a second time: the polling watcher rejects that and startup fails
// with "watch exists".
func TestWatchConfiguredDirsSkipsDirsAlreadyWatched(t *testing.T) {
	for _, tc := range []struct {
		name string
		root string
	}{
		{name: "normal root", root: "app"},
		{name: "dot-named root", root: ".myproject"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), tc.root)
			for _, dir := range []string{"pkg", filepath.Join("web", "js")} {
				require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o755))
			}

			cfg := defaultConfig()
			cfg.Root = root
			cfg.Build.Rules = []cfgRule{{
				Name:       "web",
				Cmd:        "unused",
				IncludeDir: []string{"web"},
			}}
			require.NoError(t, cfg.Build.normalizeRules(root))

			w := &uniqueAddTestWatcher{}
			e := &Engine{
				config:        &cfg,
				logger:        newLogger(&cfg),
				watcher:       w,
				watcherStopCh: make(chan bool),
			}
			t.Cleanup(func() { close(e.watcherStopCh) })

			require.NoError(t, e.watchConfiguredDirs())

			// Each directory is registered exactly once, including the rule dir and its child.
			require.ElementsMatch(t, []string{
				root,
				filepath.Join(root, "pkg"),
				filepath.Join(root, "web"),
				filepath.Join(root, "web", "js"),
			}, w.added)
		})
	}
}

// Switching git branches can delete a configured directory and create it again later. No event
// reports the new one when its parent is not watched.
func TestConfiguredDirIsWatchedAgainAfterItReturns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		configure func(t *testing.T, cfg *Config) (dir string)
	}{
		{"include_dir", func(_ *testing.T, cfg *Config) string {
			cfg.Build.IncludeDir = []string{"pkg"}
			return filepath.Join(cfg.Root, "pkg")
		}},
		{"include_dir when polling", func(_ *testing.T, cfg *Config) string {
			cfg.Build.Poll = true
			cfg.Build.IncludeDir = []string{"pkg"}
			return filepath.Join(cfg.Root, "pkg")
		}},
		{"include_dir outside root", func(t *testing.T, cfg *Config) string {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			dir := filepath.Join(base, "pkg")
			cfg.Build.IncludeDir = []string{dir}
			return dir
		}},
		{"rule include_dir", func(t *testing.T, cfg *Config) string {
			cfg.Build.IncludeDir = []string{"cmd"}
			cfg.Build.Rules = []cfgRule{{Cmd: "unused", IncludeDir: []string{"pkg"}}}
			require.NoError(t, cfg.Build.normalizeRules(cfg.Root))
			return filepath.Join(cfg.Root, "pkg")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			cfg := defaultConfig()
			cfg.Root = root
			cfg.Build.IncludeExt = []string{"go"}
			dir := tc.configure(t, &cfg)
			cfg.Build.normalizeIncludeDirs(root)
			file := filepath.Join(dir, "sub", "a.go")
			writeFile(t, file, "package sub\n")

			w, err := newWatcher(&cfg)
			require.NoError(t, err)
			e := &Engine{
				config:        &cfg,
				logger:        newLogger(&cfg),
				watcher:       w,
				eventCh:       make(chan buildEvent, 50),
				ruleEventChs:  []chan string{make(chan string, 50)},
				watcherStopCh: make(chan bool),
				exitCh:        make(chan bool),
			}
			t.Cleanup(func() {
				close(e.exitCh)
				close(e.watcherStopCh)
				require.NoError(t, e.watcher.Close())
			})
			require.NoError(t, e.watchConfiguredDirs())

			requireQueued := func(what string) {
				t.Helper()
				timeout := time.After(5 * time.Second)
				for {
					select {
					case event := <-e.eventCh:
						if event.filename == file {
							return
						}
					case path := <-e.ruleEventChs[0]:
						if path == file {
							return
						}
					case <-timeout:
						t.Fatalf("%s was not queued", what)
					}
				}
			}
			settle := func() {
				time.Sleep(50 * time.Millisecond)
				for len(e.eventCh) > 0 {
					<-e.eventCh
				}
				for len(e.ruleEventChs[0]) > 0 {
					<-e.ruleEventChs[0]
				}
			}

			// The second round shows that the new watch handles this too.
			for range 2 {
				require.NoError(t, os.RemoveAll(dir))
				requireQueued("the deleted file")
				settle()
				writeFile(t, file, "package sub\n")
				requireQueued("the file that is back")
				settle()
				writeFile(t, file, "package sub\n\nvar X = 1\n")
				requireQueued("an edit")
				settle()
			}
		})
	}
}

// The directory can be back before its Remove event is handled.
func TestWatchNewDirStaleRemoveOfRecreatedDir(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "pkg")
	file := filepath.Join(dir, "a.go")
	writeFile(t, file, "package pkg\n")

	cfg := defaultConfig()
	cfg.Root = root
	cfg.Build.IncludeExt = []string{"go"}
	cfg.Build.IncludeDir = []string{"pkg"}
	cfg.Build.normalizeIncludeDirs(root)

	w := &recordingTestWatcher{}
	synctest.Test(t, func(t *testing.T) {
		e := &Engine{
			config:        &cfg,
			logger:        newLogger(&cfg),
			watcher:       w,
			eventCh:       make(chan buildEvent, 1),
			watcherStopCh: make(chan bool),
		}
		defer close(e.watcherStopCh)
		e.watchNewDir(fsnotify.Event{Name: dir, Op: fsnotify.Remove})
		synctest.Wait()
		require.Equal(t, []string{dir}, w.added)
		require.Len(t, e.eventCh, 1)
		require.Equal(t, buildEvent{filename: file, discovered: true}, <-e.eventCh)
	})
}

// synctest fails if anything still waits for the directory after air has exited.
func TestExitWhileConfiguredDirIsGone(t *testing.T) {
	cfg := defaultConfig()
	cfg.Root = t.TempDir()
	cfg.Build.IncludeDir = []string{"pkg"}
	cfg.Build.normalizeIncludeDirs(cfg.Root)
	dir := filepath.Join(cfg.Root, "pkg")

	synctest.Test(t, func(_ *testing.T) {
		e := &Engine{config: &cfg, logger: newLogger(&cfg), exitCh: make(chan bool)}
		e.watchedPaths.Store(dir, struct{}{})
		e.queueFilesOfGoneDir(dir)
		time.Sleep(time.Minute)
		close(e.exitCh)
	})
}

// An external include_dir renamed away and restored before its Remove event
// is handled must stay watched: its parent is not watched, so no Create event
// would re-add it, and later edits would never trigger a rebuild.
func TestWatchNewDirStaleRemoveKeepsPollingWatch(t *testing.T) {
	root := t.TempDir()
	external := filepath.Join(t.TempDir(), "pkg")
	require.NoError(t, os.Mkdir(external, 0o755))
	file := filepath.Join(external, "main.go")
	require.NoError(t, os.WriteFile(file, []byte("package pkg\n"), 0o644))

	cfg := defaultConfig()
	cfg.Root = root
	cfg.Build.IncludeExt = []string{"go"}

	e := &Engine{
		config:        &cfg,
		logger:        newLogger(&cfg),
		watcher:       filenotify.NewPollingWatcher(10 * time.Millisecond),
		eventCh:       make(chan buildEvent, 5),
		watcherStopCh: make(chan bool),
	}
	t.Cleanup(func() {
		close(e.watcherStopCh)
		require.NoError(t, e.watcher.Close())
	})
	require.NoError(t, e.watchPath(external, &watchSet{}))

	// The directory exists again by the time the Remove event is handled.
	e.watchNewDir(fsnotify.Event{Name: external, Op: fsnotify.Remove})

	require.NoError(t, os.WriteFile(file, []byte("package pkg\n\nvar X = 1\n"), 0o644))
	select {
	case event := <-e.eventCh:
		require.Equal(t, file, event.filename)
	case <-time.After(5 * time.Second):
		t.Fatal("edit in restored include_dir did not queue a build event; stale Remove dropped the watch")
	}
}

// An external include_dir restored with a new nested directory: the next
// Create walks the tree again, but the root is already watched. The walk must
// continue past it so the nested directory gets a watch; otherwise edits
// under nested/ never trigger a rebuild.
func TestWatchTreeContinuesPastAlreadyWatchedDir(t *testing.T) {
	root := t.TempDir()
	external := filepath.Join(t.TempDir(), "pkg")
	require.NoError(t, os.Mkdir(external, 0o755))

	cfg := defaultConfig()
	cfg.Root = root
	cfg.Build.IncludeExt = []string{"go"}

	e := &Engine{
		config:        &cfg,
		logger:        newLogger(&cfg),
		watcher:       filenotify.NewPollingWatcher(10 * time.Millisecond),
		eventCh:       make(chan buildEvent, 5),
		watcherStopCh: make(chan bool),
	}
	t.Cleanup(func() {
		close(e.watcherStopCh)
		require.NoError(t, e.watcher.Close())
	})
	require.NoError(t, e.watchPath(external, &watchSet{}))

	// nested/ appears while the directory is away; the restored tree is then
	// walked again on the next Create event.
	nested := filepath.Join(external, "nested")
	require.NoError(t, os.Mkdir(nested, 0o755))
	file := filepath.Join(nested, "main.go")
	require.NoError(t, os.WriteFile(file, []byte("package nested\n"), 0o644))

	require.NoError(t, e.watchTree(external, nil))

	require.NoError(t, os.WriteFile(file, []byte("package nested\n\nvar X = 1\n"), 0o644))
	select {
	case event := <-e.eventCh:
		require.Equal(t, file, event.filename)
	case <-time.After(5 * time.Second):
		t.Fatal("edit in nested dir of restored include_dir did not queue a build event; walk stopped at already-watched root")
	}
}

// uniqueAddTestWatcher records every path registered with Add and, like the polling watcher,
// rejects a path that was already added. It sends no OS events.
type uniqueAddTestWatcher struct {
	added []string
}

func (w *uniqueAddTestWatcher) Events() <-chan fsnotify.Event {
	return nil
}

func (w *uniqueAddTestWatcher) Errors() <-chan error {
	return nil
}

func (w *uniqueAddTestWatcher) Add(name string) error {
	for _, p := range w.added {
		if p == name {
			w.added = append(w.added, name)
			return filenotify.ErrWatchExists
		}
	}
	w.added = append(w.added, name)
	return nil
}

func (w *uniqueAddTestWatcher) Remove(string) error {
	return nil
}

func (w *uniqueAddTestWatcher) Close() error {
	return nil
}

// recordingTestWatcher records every path registered with Add and sends no OS
// events.
type recordingTestWatcher struct {
	added []string
	onAdd func(name string)
}

func (w *recordingTestWatcher) Events() <-chan fsnotify.Event {
	return nil
}

func (w *recordingTestWatcher) Errors() <-chan error {
	return nil
}

func (w *recordingTestWatcher) Add(name string) error {
	w.added = append(w.added, name)
	if w.onAdd != nil {
		w.onAdd(name)
	}
	return nil
}

func (w *recordingTestWatcher) Remove(string) error {
	return nil
}

func (w *recordingTestWatcher) Close() error {
	return nil
}

// discoveryTestWatcher accepts registrations but sends no OS events. The test
// injects a directory event so only discovery can enqueue the existing files.
type discoveryTestWatcher struct{}

func (discoveryTestWatcher) Events() <-chan fsnotify.Event { return nil }
func (discoveryTestWatcher) Errors() <-chan error          { return nil }
func (discoveryTestWatcher) Add(string) error              { return nil }
func (discoveryTestWatcher) Remove(string) error           { return nil }
func (discoveryTestWatcher) Close() error                  { return nil }

func TestCleanupRightAfterWatchPath(t *testing.T) {
	e, w := startClosingTestWatcher(t)
	e.cleanup()
	requireWatcherStopped(t, e, w)
}

func TestWatchPathExitsOnChannelClose(t *testing.T) {
	// Leave the stop signal and the other channel open so only the
	// selected channel can cause the watch goroutine to exit.
	t.Run("events", func(t *testing.T) {
		e, w := startClosingTestWatcher(t)
		close(w.events)
		requireWatcherStopped(t, e, w)
	})
	t.Run("errors", func(t *testing.T) {
		e, w := startClosingTestWatcher(t)
		close(w.errors)
		requireWatcherStopped(t, e, w)
	})
}

func startClosingTestWatcher(t *testing.T) (*Engine, *closingTestWatcher) {
	t.Helper()
	cfg := defaultConfig()
	cfg.Root = t.TempDir()

	w := &closingTestWatcher{
		events: make(chan fsnotify.Event),
		errors: make(chan error),
	}
	e := &Engine{
		config:        &cfg,
		logger:        newLogger(&cfg),
		watcher:       w,
		watcherStopCh: make(chan bool, 10),
		exitCh:        make(chan bool),
		exiter:        defaultExiter{},
		proxy:         NewProxy(&cfg.Proxy),
	}

	t.Cleanup(func() { close(e.watcherStopCh) })
	require.NoError(t, e.watchPath(cfg.Root, &watchSet{}))
	return e, w
}

func requireWatcherStopped(t *testing.T, e *Engine, w *closingTestWatcher) {
	t.Helper()
	require.Eventually(t, func() bool {
		e.mu.RLock()
		defer e.mu.RUnlock()
		// A zero count alone can also mean the goroutine hasn't started.
		return w.reads.Load() > 0 && e.watchers == 0
	}, 5*time.Second, 10*time.Millisecond, "watch goroutine did not exit")
}

type closingTestWatcher struct {
	events chan fsnotify.Event
	errors chan error
	reads  atomic.Int32
}

func (w *closingTestWatcher) Events() <-chan fsnotify.Event {
	w.reads.Add(1)
	return w.events
}

func (w *closingTestWatcher) Errors() <-chan error {
	return w.errors
}

func (w *closingTestWatcher) Add(string) error {
	return nil
}

func (w *closingTestWatcher) Remove(string) error {
	return nil
}

func (w *closingTestWatcher) Close() error {
	close(w.events)
	close(w.errors)
	return nil
}

func TestWatchConfiguredDirsIncludeFileInSkippedDir(t *testing.T) {
	for _, tc := range []struct {
		name  string
		file  string
		build func(*cfgBuild)
	}{
		{name: "outside include_dir", file: "config/app.yaml", build: func(b *cfgBuild) { b.IncludeDir = []string{"cmd"} }},
		{name: "in exclude_dir", file: "assets/app.yaml"},
		{name: "in hidden dir", file: ".config/app.yaml"},
	} {
		for _, poll := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s poll=%v", tc.name, poll), func(t *testing.T) {
				root := t.TempDir()
				require.NoError(t, os.Mkdir(filepath.Join(root, "cmd"), 0o755))
				path := filepath.Join(root, filepath.FromSlash(tc.file))
				require.NoError(t, os.Mkdir(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte("v: 1\n"), 0o644))

				cfg := defaultConfig()
				cfg.Root = root
				cfg.Build.Poll = poll
				cfg.Build.IncludeFile = []string{filepath.FromSlash(tc.file)}
				if tc.build != nil {
					tc.build(&cfg.Build)
				}
				cfg.Build.normalizeIncludeDirs(root)

				e, err := NewEngineWithConfig(&cfg, false)
				require.NoError(t, err)
				t.Cleanup(func() {
					close(e.exitCh)
					close(e.watcherStopCh)
					require.Eventually(t, func() bool {
						e.mu.RLock()
						defer e.mu.RUnlock()
						return e.watchers == 0
					}, 3*time.Second, 10*time.Millisecond)
					require.NoError(t, e.watcher.Close())
				})
				require.NoError(t, e.watchConfiguredDirs())

				// A different size, so polling sees it even with coarse file timestamps.
				require.NoError(t, os.WriteFile(path, []byte("v: 200\n"), 0o644))
				select {
				case event := <-e.eventCh:
					require.Equal(t, path, event.filename)
				case <-time.After(3 * time.Second):
					t.Fatal("editing the include_file did not queue an event")
				}
			})
		}
	}
}

type failingFileWatcher struct {
	discoveryTestWatcher
	path string
}

func (w failingFileWatcher) Add(name string) error {
	if name == w.path {
		return os.ErrPermission
	}
	return nil
}

func TestWatchConfiguredDirsUnwatchableIncludeFileInSkippedDir(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "assets", "app.yaml")
	require.NoError(t, os.Mkdir(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("v: 1\n"), 0o644))

	cfg := defaultConfig()
	cfg.Root = root
	cfg.Build.IncludeFile = []string{filepath.Join("assets", "app.yaml")}
	e, err := NewEngineWithConfig(&cfg, false)
	require.NoError(t, err)
	require.NoError(t, e.watcher.Close())
	e.watcher = failingFileWatcher{path: path}
	t.Cleanup(func() { close(e.watcherStopCh) })

	require.NoError(t, e.watchConfiguredDirs())
}

func TestWatchConfiguredDirsRuleIncludeFileInSkippedDir(t *testing.T) {
	for _, tc := range []struct {
		name  string
		file  string
		build func(*cfgBuild)
	}{
		{name: "outside include_dir", file: "api/openapi.yaml", build: func(b *cfgBuild) { b.IncludeDir = []string{"cmd"} }},
		{name: "in exclude_dir", file: "assets/openapi.yaml"},
		{name: "in hidden dir", file: ".config/openapi.yaml"},
	} {
		for _, poll := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s poll=%v", tc.name, poll), func(t *testing.T) {
				root := t.TempDir()
				require.NoError(t, os.Mkdir(filepath.Join(root, "cmd"), 0o755))
				path := filepath.Join(root, filepath.FromSlash(tc.file))
				require.NoError(t, os.Mkdir(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte("v: 1\n"), 0o644))

				cfg := defaultConfig()
				cfg.Root = root
				cfg.Build.Poll = poll
				cfg.Build.Rules = []cfgRule{{Cmd: "unused", IncludeFile: []string{tc.file}}}
				if tc.build != nil {
					tc.build(&cfg.Build)
				}
				cfg.Build.normalizeIncludeDirs(root)
				require.NoError(t, cfg.Build.normalizeRules(root))

				e, err := NewEngineWithConfig(&cfg, false)
				require.NoError(t, err)
				t.Cleanup(func() {
					close(e.exitCh)
					close(e.watcherStopCh)
					// Closing the watcher under a running watch goroutine panics it.
					require.Eventually(t, func() bool {
						e.mu.RLock()
						defer e.mu.RUnlock()
						return e.watchers == 0
					}, 3*time.Second, 10*time.Millisecond)
					require.NoError(t, e.watcher.Close())
				})
				require.NoError(t, e.watchConfiguredDirs())

				// A different size, so polling sees it even with coarse file timestamps.
				require.NoError(t, os.WriteFile(path, []byte("v: 200\n"), 0o644))
				select {
				case filename := <-e.ruleEventChs[0]:
					require.Equal(t, path, filename)
				case <-time.After(3 * time.Second):
					t.Fatal("editing the rule's include_file did not queue an event")
				}
			})
		}
	}
}

func TestWatchConfiguredDirsRuleIncludeFileWatches(t *testing.T) {
	root := t.TempDir()
	for _, file := range []string{"docs/api.yaml", "assets/api.yaml", "assets/skip.yaml", "assets/other.yaml"} {
		path := filepath.Join(root, filepath.FromSlash(file))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("v: 1\n"), 0o644))
	}

	cfg := defaultConfig()
	cfg.Root = root
	cfg.Build.Rules = []cfgRule{
		{Cmd: "unused", IncludeFile: []string{"docs/api.yaml", "assets/api.yaml", "assets/skip.yaml", "assets/missing.yaml"}, ExcludeRegex: []string{`skip\.yaml$`}},
		// other.yaml is not under this rule's include_dir, so the rule never matches it.
		{Cmd: "unused", IncludeDir: []string{"docs"}, IncludeFile: []string{"assets/other.yaml"}},
	}
	require.NoError(t, cfg.Build.normalizeRules(root))

	w := notifyAddWatcher{added: make(chan string, 10)}
	e := &Engine{
		config:        &cfg,
		logger:        newLogger(&cfg),
		watcher:       w,
		ruleEventChs:  []chan string{make(chan string, 5), make(chan string, 5)},
		watcherStopCh: make(chan bool),
	}
	t.Cleanup(func() { close(e.watcherStopCh) })
	require.NoError(t, e.watchConfiguredDirs())
	var added []string
	for len(w.added) > 0 {
		added = append(added, <-w.added)
	}

	// docs is watched as a directory, so its file needs no watch of its own.
	file := filepath.Join(root, "assets", "api.yaml")
	require.ElementsMatch(t, []string{root, filepath.Join(root, "docs"), file}, added)

	// An atomic save replaces the file and ends its own watch, so it has to be added again.
	e.queueFileEvent(file, true, false)
	require.Equal(t, file, <-e.ruleEventChs[0])
	select {
	case path := <-w.added:
		require.Equal(t, file, path)
	case <-time.After(3 * time.Second):
		t.Fatal("the rule's include_file was not watched again")
	}
}

// notifyAddWatcher sends every path registered with Add to added.
type notifyAddWatcher struct {
	discoveryTestWatcher
	added chan string
}

func (w notifyAddWatcher) Add(name string) error {
	w.added <- name
	return nil
}

func TestQueueFileEventIncludeFileInExcludedRuleDir(t *testing.T) {
	root := t.TempDir()
	cfg := defaultConfig()
	cfg.Root = root
	cfg.Build.ExcludeDir = []string{"web"}
	cfg.Build.IncludeFile = []string{"web/layout.html"}
	cfg.Build.IncludeExt = []string{"html", "js"}
	cfg.Build.Rules = []cfgRule{{Cmd: "unused", IncludeDir: []string{"web"}, IncludeExt: []string{"js"}}}
	require.NoError(t, cfg.Build.normalizeRules(root))

	e := &Engine{
		config:       &cfg,
		logger:       newLogger(&cfg),
		eventCh:      make(chan buildEvent, 2),
		exitCh:       make(chan bool),
		ruleEventChs: []chan string{make(chan string, 1)},
	}

	e.queueFileEvent(filepath.Join(root, "web", "other.html"), false, false)
	require.Empty(t, e.eventCh)

	file := filepath.Join(root, "web", "layout.html")
	e.queueFileEvent(file, false, false)
	require.Len(t, e.eventCh, 1)
	require.Equal(t, file, (<-e.eventCh).filename)
}
