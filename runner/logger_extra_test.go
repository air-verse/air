package runner

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/fatih/color"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureColorOutput redirects the writer fatih/color logs to, so colored log
// lines can be asserted on instead of leaking into the test output.
func captureColorOutput(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	orig := color.Error
	origNoColor := color.NoColor
	color.Error = &buf
	color.NoColor = true
	t.Cleanup(func() {
		color.Error = orig
		color.NoColor = origNoColor
	})
	return &buf
}

func TestGetColorFallsBackToWhite(t *testing.T) {
	t.Parallel()

	assert.Equal(t, color.FgRed, getColor("red"))
	assert.Equal(t, color.FgWhite, getColor("white"))
	assert.Equal(t, color.FgWhite, getColor("not-a-color"))
}

func TestGetLoggerFallsBackToRawLogger(t *testing.T) {
	// Not parallel: captureColorOutput swaps package-level color state.
	buf := captureColorOutput(t)

	cfg := defaultConfig()
	l := newLogger(&cfg)
	require.NotNil(t, l)

	// Known names come from the configured loggers.
	assert.NotNil(t, l.main())
	assert.NotNil(t, l.build())
	assert.NotNil(t, l.runner())
	assert.NotNil(t, l.watcher())

	// An unknown name falls back to the raw logger, which still logs.
	l.getLogger("no-such-logger")("fallback message")
	assert.NotNil(t, rawLogger(cfg.Log))
	assert.Empty(t, buf.String(), "raw logger should not write through color.Error")
}

func TestNewLogFuncSilentSkipsOutput(t *testing.T) {
	buf := captureColorOutput(t)

	logFn := newLogFunc("white", cfgLog{Silent: true})
	logFn("should not be printed")

	assert.Empty(t, buf.String())
}

func TestNewLogFuncSkipsEmptyMessage(t *testing.T) {
	buf := captureColorOutput(t)

	logFn := newLogFunc("white", cfgLog{})
	logFn("   \n  ")

	assert.Empty(t, buf.String())
}

func TestNewLogFuncAddsTime(t *testing.T) {
	buf := captureColorOutput(t)

	logFn := newLogFunc("white", cfgLog{AddTime: true})
	logFn("hello %s", "air")

	out := buf.String()
	assert.Contains(t, out, "hello air")
	assert.Regexp(t, `^\[\d{2}:\d{2}:\d{2}\] `, out)
}

func TestNewLoggerReturnsNilWithoutConfig(t *testing.T) {
	t.Parallel()

	assert.Nil(t, newLogger(nil))
}

func captureStderrOutput(t *testing.T, fn func()) string {
	t.Helper()
	oldStderr := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w
	defer func() { os.Stderr = oldStderr }()

	fn()
	require.NoError(t, w.Close())
	out, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	return string(out)
}

func TestDefaultAndFallbackLoggersRespectLogConfig(t *testing.T) {
	// Not parallel: swaps package-level color.Error and os.Stderr.
	t.Run("silent suppresses default and fallback loggers", func(t *testing.T) {
		buf := captureColorOutput(t)
		cfg := defaultConfig()
		cfg.Log.Silent = true
		l := newLogger(&cfg)
		require.NotNil(t, l)

		stderrOut := captureStderrOutput(t, func() {
			l.getLogger("default")("should be silent")
			l.getLogger("no-such-logger")("should also be silent")
		})

		assert.Empty(t, buf.String(), "default logger must respect log.silent")
		assert.Empty(t, stderrOut, "fallback raw logger must respect log.silent")
	})

	t.Run("add time applies to default and fallback loggers", func(t *testing.T) {
		buf := captureColorOutput(t)
		cfg := defaultConfig()
		cfg.Log.AddTime = true
		l := newLogger(&cfg)
		require.NotNil(t, l)

		stderrOut := captureStderrOutput(t, func() {
			l.getLogger("default")("default timed")
			l.getLogger("no-such-logger")("fallback timed")
		})

		assert.Regexp(t, `^\[\d{2}:\d{2}:\d{2}\] default timed\n$`, buf.String())
		assert.Regexp(t, `^\[\d{2}:\d{2}:\d{2}\] fallback timed\n$`, stderrOut)
	})
}

func TestGetColorCaseAndWhitespaceInsensitive(t *testing.T) {
	t.Parallel()

	assert.Equal(t, color.FgRed, getColor("RED"))
	assert.Equal(t, color.FgYellow, getColor("Yellow"))
	assert.Equal(t, color.FgCyan, getColor("  cyan  "))
	assert.Equal(t, color.FgWhite, getColor("  not-a-color  "))
}

func TestNewLogFuncRawColorCaseAndWhitespaceInsensitive(t *testing.T) {
	// Not parallel: swaps package-level color.Error and os.Stderr.
	for _, rawName := range []string{"RAW", "  raw  ", "Raw"} {
		t.Run(rawName, func(t *testing.T) {
			buf := captureColorOutput(t)
			logFn := newLogFunc(rawName, cfgLog{})

			stderrOut := captureStderrOutput(t, func() {
				logFn("raw message")
			})

			assert.Empty(t, buf.String(), "raw color %q should bypass color.Error", rawName)
			assert.Equal(t, "raw message\n", stderrOut)
		})
	}
}
