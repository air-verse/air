package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLogFilteringWithDebug(t *testing.T) {
	for _, tt := range []struct {
		name  string
		log   cfgLog
		debug bool
		want  string
	}{
		{"normal", cfgLog{}, false, "main\nbuild\nrunner\nwatcher\n"},
		{"main only", cfgLog{MainOnly: true}, false, "main\n"},
		{"debug overrides main only", cfgLog{MainOnly: true}, true, "main\nmain debug\nbuild\nrunner\nwatcher\nwatcher debug\n"},
		{"silent overrides debug", cfgLog{Silent: true}, true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out := captureColorOutput(t)
			cfg := defaultConfig()
			cfg.Log = tt.log
			e := Engine{config: &cfg, logger: newLogger(&cfg), debugMode: tt.debug}

			e.mainLog("main")
			e.mainDebug("main %s", "debug")
			e.buildLog("build")
			e.runnerLog("runner")
			e.watcherLog("watcher")
			e.watcherDebug("watcher %s", "debug")

			assert.Equal(t, tt.want, out.String())
		})
	}
}

func TestIncludeDirsOutsideProject(t *testing.T) {
	root := t.TempDir()
	external := t.TempDir()
	cfg := Config{Root: root}
	cfg.Build.IncludeDir = []string{"src", external}
	cfg.Build.normalizeIncludeDirs(root)
	e := Engine{config: &cfg}

	include, walk := e.checkIncludeDir(filepath.Join(external, "pkg"))
	assert.True(t, include)
	assert.True(t, walk)
	// A relative event cannot be classified under an absolute root.
	assert.False(t, isSubPath(root, "src"))

	// Recomputing without a project root must drop both kinds of cached paths.
	cfg.Build.normalizeIncludeDirs("")
	assert.Empty(t, cfg.Build.includeDirAbs)
	assert.Empty(t, cfg.Build.extraIncludeDirs)
}

// "link/.." means the parent of the link's target to the OS, but the current directory once the
// path is cleaned. If the cleaned path does not exist, the answer is unknown.
func TestContainsDirMissingCleanedPath(t *testing.T) {
	outside := t.TempDir()
	for _, dir := range []string{"target", "project"} {
		require.NoError(t, os.Mkdir(filepath.Join(outside, dir), 0o755))
	}
	t.Chdir(t.TempDir())
	if err := os.Symlink(filepath.Join(outside, "target"), "link"); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	dir, err := os.Stat(outside)
	require.NoError(t, err)

	sep := string(filepath.Separator)
	holds, err := containsDir(dir, "link"+sep+".."+sep+"project")
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.False(t, holds)
}
