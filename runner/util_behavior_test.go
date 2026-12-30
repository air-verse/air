package runner

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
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
