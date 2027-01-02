package runner

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeFile creates path (including parents) with the given contents.
func writeFile(t *testing.T, path, contents string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
}

func TestEngineCacheFileChecksums(t *testing.T) {
	tmpDir := t.TempDir()

	writeFile(t, filepath.Join(tmpDir, "main.go"), "package main\n")
	writeFile(t, filepath.Join(tmpDir, "internal", "app.go"), "package internal\n")
	writeFile(t, filepath.Join(tmpDir, "README.md"), "docs\n")           // extension not watched
	writeFile(t, filepath.Join(tmpDir, "skip.go"), "package skip\n")     // exclude_file
	writeFile(t, filepath.Join(tmpDir, "app_test.go"), "package main\n") // exclude_regex
	writeFile(t, filepath.Join(tmpDir, "tmp", "main.go"), "package tmp\n")
	writeFile(t, filepath.Join(tmpDir, "vendor", "dep.go"), "package dep\n")
	writeFile(t, filepath.Join(tmpDir, ".hidden", "hidden.go"), "package hidden\n")

	cfg := defaultConfig()
	cfg.Root = tmpDir
	cfg.TmpDir = "tmp"
	cfg.Build.IncludeExt = []string{"go"}
	cfg.Build.ExcludeDir = []string{"vendor"}
	cfg.Build.ExcludeFile = []string{"skip.go"}
	cfg.Build.ExcludeRegex = []string{"_test.go"}
	require.NoError(t, cfg.preprocess(nil))

	engine, err := NewEngineWithConfig(&cfg, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.watcher.Close() })

	require.NoError(t, engine.cacheFileChecksums(cfg.Root, &watchSet{}))

	cached := func(rel string) bool {
		path := filepath.Join(cfg.Root, rel)
		checksum, err := fileChecksum(path)
		require.NoError(t, err)
		// updateFileChecksum reports false when the checksum is already stored.
		return !engine.fileChecksums.updateFileChecksum(path, checksum)
	}

	assert.True(t, cached("main.go"), "watched file should be cached")
	assert.True(t, cached(filepath.Join("internal", "app.go")), "watched file in subdir should be cached")

	assert.False(t, cached("README.md"), "unwatched extension should not be cached")
	assert.False(t, cached("skip.go"), "exclude_file match should not be cached")
	assert.False(t, cached("app_test.go"), "exclude_regex match should not be cached")
	assert.False(t, cached(filepath.Join("vendor", "dep.go")), "exclude_dir content should not be cached")
	assert.False(t, cached(filepath.Join(".hidden", "hidden.go")), "hidden dir content should not be cached")
}

func TestEngineCacheFileChecksumsHiddenRoot(t *testing.T) {
	// The project folder itself is dot-named, as in ~/.myproject.
	tmpDir := filepath.Join(t.TempDir(), ".myproject")

	writeFile(t, filepath.Join(tmpDir, "main.go"), "package main\n")
	writeFile(t, filepath.Join(tmpDir, "internal", "app.go"), "package internal\n")
	writeFile(t, filepath.Join(tmpDir, ".git", "hook.go"), "package hook\n")
	writeFile(t, filepath.Join(tmpDir, "internal", ".cache", "gen.go"), "package gen\n")

	cfg := defaultConfig()
	cfg.Root = tmpDir
	cfg.Build.IncludeExt = []string{"go"}
	require.NoError(t, cfg.preprocess(nil))

	engine, err := NewEngineWithConfig(&cfg, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.watcher.Close() })

	require.NoError(t, engine.cacheFileChecksums(cfg.Root, &watchSet{}))

	cached := func(rel string) bool {
		path := filepath.Join(cfg.Root, rel)
		checksum, err := fileChecksum(path)
		require.NoError(t, err)
		// updateFileChecksum reports false when the checksum is already stored.
		return !engine.fileChecksums.updateFileChecksum(path, checksum)
	}

	assert.True(t, cached("main.go"), "file in a dot-named root should be cached")
	assert.True(t, cached(filepath.Join("internal", "app.go")), "file in a subdir of a dot-named root should be cached")
	assert.False(t, cached(filepath.Join(".git", "hook.go")), "hidden dir below the root should not be cached")
	assert.False(t, cached(filepath.Join("internal", ".cache", "gen.go")), "nested hidden dir should not be cached")
}

func TestEngineCacheFileChecksumsPastExcludedSymlinks(t *testing.T) {
	tmpDir := t.TempDir()

	writeFile(t, filepath.Join(tmpDir, "main.go"), "package main\n")
	writeFile(t, filepath.Join(tmpDir, "web", "main.go"), "package web\n")

	// A symlink is not a directory, even when its name is an excluded one.
	shared := t.TempDir()
	for _, link := range []string{".env", filepath.Join("web", "assets")} {
		if err := os.Symlink(shared, filepath.Join(tmpDir, link)); err != nil {
			t.Skipf("cannot create symlink on this system: %v", err)
		}
	}

	cfg := defaultConfig()
	cfg.Root = tmpDir
	cfg.Build.IncludeExt = []string{"go"}
	cfg.Build.ExcludeDir = []string{"web/assets"}
	require.NoError(t, cfg.preprocess(nil))

	engine, err := NewEngineWithConfig(&cfg, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.watcher.Close() })

	require.NoError(t, engine.cacheFileChecksums(cfg.Root, &watchSet{}))

	cached := func(rel string) bool {
		path := filepath.Join(cfg.Root, rel)
		checksum, err := fileChecksum(path)
		require.NoError(t, err)
		// updateFileChecksum reports false when the checksum is already stored.
		return !engine.fileChecksums.updateFileChecksum(path, checksum)
	}

	assert.True(t, cached("main.go"), "file after a hidden symlink should be cached")
	assert.True(t, cached(filepath.Join("web", "main.go")), "file next to an excluded symlink should be cached")
}

func TestEngineCacheFileChecksumsPastBrokenSymlinks(t *testing.T) {
	for name, target := range map[string]string{
		"missing target": "does-not-exist",
		"self loop":      "a-link",
	} {
		t.Run(name, func(t *testing.T) {
			tmpDir := t.TempDir()
			writeFile(t, filepath.Join(tmpDir, "main.go"), "package main\n")
			// The walk is in lexical order, so the link comes before main.go.
			if err := os.Symlink(target, filepath.Join(tmpDir, "a-link")); err != nil {
				t.Skipf("cannot create symlink on this system: %v", err)
			}

			cfg := defaultConfig()
			cfg.Root = tmpDir
			cfg.Build.IncludeExt = []string{"go"}
			cfg.Build.FollowSymlink = true
			require.NoError(t, cfg.preprocess(nil))

			engine, err := NewEngineWithConfig(&cfg, false)
			require.NoError(t, err)
			t.Cleanup(func() { _ = engine.watcher.Close() })

			require.NoError(t, engine.cacheFileChecksums(cfg.Root, &watchSet{}))
			assert.False(t, engine.isModified(filepath.Join(cfg.Root, "main.go")), "file after a broken symlink should be cached")
		})
	}
}

func TestEngineCacheFileChecksumsMissingRoot(t *testing.T) {
	tmpDir := t.TempDir()

	cfg := defaultConfig()
	cfg.Root = tmpDir
	require.NoError(t, cfg.preprocess(nil))

	engine, err := NewEngineWithConfig(&cfg, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.watcher.Close() })

	assert.Error(t, engine.cacheFileChecksums(filepath.Join(tmpDir, "does-not-exist"), &watchSet{}))
}

func TestEnginePrimeChecksumIgnoresUnreadableFile(t *testing.T) {
	tmpDir := t.TempDir()

	cfg := defaultConfig()
	cfg.Root = tmpDir
	require.NoError(t, cfg.preprocess(nil))

	engine, err := NewEngineWithConfig(&cfg, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.watcher.Close() })

	missing := filepath.Join(tmpDir, "gone.go")
	engine.primeChecksum(missing)

	// Nothing was stored, so the first real update reports a change.
	writeFile(t, missing, "package main\n")
	checksum, err := fileChecksum(missing)
	require.NoError(t, err)
	assert.True(t, engine.fileChecksums.updateFileChecksum(missing, checksum))
}

func TestEngineIsExcludeFile(t *testing.T) {
	tmpDir := t.TempDir()

	cfg := defaultConfig()
	cfg.Root = tmpDir
	// isExcludeFile matches with filepath.Match, so the directory pattern has
	// to use the platform separator to match on Windows too.
	cfg.Build.ExcludeFile = []string{"skip.go", filepath.Join("docs", "*.md")}
	require.NoError(t, cfg.preprocess(nil))

	engine, err := NewEngineWithConfig(&cfg, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.watcher.Close() })

	assert.True(t, engine.isExcludeFile(filepath.Join(cfg.Root, "skip.go")))
	assert.True(t, engine.isExcludeFile(filepath.Join(cfg.Root, "docs", "readme.md")))
	assert.False(t, engine.isExcludeFile(filepath.Join(cfg.Root, "main.go")))
	assert.False(t, engine.isExcludeFile(filepath.Join(cfg.Root, "docs", "nested", "readme.md")))
}

func TestEngineIsModifiedRestoredFile(t *testing.T) {
	for name, remove := range map[string]func(string) error{
		"deleted": os.Remove,
		"emptied": func(path string) error { return os.Truncate(path, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			tmpDir := t.TempDir()
			cfg := defaultConfig()
			cfg.Root = tmpDir
			require.NoError(t, cfg.preprocess(nil))
			engine, err := NewEngineWithConfig(&cfg, false)
			require.NoError(t, err)
			t.Cleanup(func() { _ = engine.watcher.Close() })

			path := filepath.Join(cfg.Root, "main.go")
			writeFile(t, path, "package main\n")
			engine.primeChecksum(path)
			require.False(t, engine.isModified(path))

			require.NoError(t, remove(path))
			require.True(t, engine.isModified(path))

			writeFile(t, path, "package main\n")
			assert.True(t, engine.isModified(path), "restoring the file must count as a change")
			assert.False(t, engine.isModified(path))
		})
	}
}

func TestEngineFlushEventsStoresChecksums(t *testing.T) {
	tmpDir := t.TempDir()
	cfg := defaultConfig()
	cfg.Root = tmpDir
	cfg.Build.ExcludeUnchanged = true
	require.NoError(t, cfg.preprocess(nil))
	engine, err := NewEngineWithConfig(&cfg, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.watcher.Close() })

	path := filepath.Join(cfg.Root, "main.go")
	writeFile(t, path, "package main\n")
	engine.primeChecksum(path)

	writeFile(t, path, "package main // v2\n")
	engine.eventCh <- buildEvent{filename: path}
	engine.flushEvents()
	assert.False(t, engine.isModified(path), "the flushed change is part of the next build")

	writeFile(t, path, "package main\n")
	assert.True(t, engine.isModified(path), "reverting a flushed change must count as a change")
}

// A file can be written to a new nested folder after the walk has listed the folder.
// Only its Create event reports it then, and caching it first would hide the change.
func TestNewDirFilesAreNotCachedBeforeTheirEvent(t *testing.T) {
	cfg := defaultConfig()
	cfg.Root = t.TempDir()
	cfg.Build.IncludeExt = []string{"go"}
	cfg.Build.ExcludeUnchanged = true
	require.NoError(t, cfg.preprocess(nil))

	dir := filepath.Join(cfg.Root, "new")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "late.go")
	writeFile(t, path, "package late\n")

	synctest.Test(t, func(t *testing.T) {
		e := &Engine{
			config:        &cfg,
			logger:        newLogger(&cfg),
			watcher:       discoveryTestWatcher{},
			eventCh:       make(chan buildEvent, 5),
			watcherStopCh: make(chan bool),
			fileChecksums: &checksumMap{m: make(map[string]string)},
		}
		defer close(e.watcherStopCh)
		e.watchNewDir(fsnotify.Event{Name: dir, Op: fsnotify.Create})
		synctest.Wait()
		assert.True(t, e.isModified(path), "the event of a new file must count as a change")
	})
}
