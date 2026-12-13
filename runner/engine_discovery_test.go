package runner

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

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

// discoveryTestWatcher accepts registrations but sends no OS events. The test
// injects a directory event so only discovery can enqueue the existing files.
type discoveryTestWatcher struct{}

func (discoveryTestWatcher) Events() <-chan fsnotify.Event { return nil }
func (discoveryTestWatcher) Errors() <-chan error          { return nil }
func (discoveryTestWatcher) Add(string) error              { return nil }
func (discoveryTestWatcher) Remove(string) error           { return nil }
func (discoveryTestWatcher) Close() error                  { return nil }
