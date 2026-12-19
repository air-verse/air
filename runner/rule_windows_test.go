package runner

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRuleWatchOnAnotherDrive(t *testing.T) {
	cfg := defaultConfig()
	cfg.Root = `C:\app`
	cfg.Build.IncludeExt = []string{"go"}
	cfg.Build.ExcludeDir = []string{"."}
	cfg.Build.Rules = []cfgRule{{
		Cmd:        "unused",
		IncludeDir: []string{`D:\shared`},
		IncludeExt: []string{"js"},
	}}
	require.NoError(t, cfg.Build.normalizeRules(cfg.Root))
	e := &Engine{
		config:  &cfg,
		logger:  newLogger(&cfg),
		eventCh: make(chan buildEvent, 1),
	}

	// Excluding the project root must not exclude files on another drive.
	const file = `D:\shared\main.go`
	e.queueFileEvent(file, false, false)
	require.Len(t, e.eventCh, 1)
	require.Equal(t, file, (<-e.eventCh).filename)
}
