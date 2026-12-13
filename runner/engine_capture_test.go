package runner

import (
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// silenceStdoutStderr points the process-wide streams at os.DevNull so tests
// that copy large command output don't flood CI logs. The swap is restored on
// cleanup. Tests using it must not call t.Parallel(): os.Stdout and os.Stderr
// are process-wide, so a parallel test would see the swapped values.
func silenceStdoutStderr(t *testing.T) {
	t.Helper()
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(t, err)
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout = devnull
	os.Stderr = devnull
	t.Cleanup(func() {
		os.Stdout = oldOut
		os.Stderr = oldErr
		require.NoError(t, devnull.Close())
	})
}

// newCaptureTestEngine builds a default-config engine rooted in a temp dir.
// capture enables the proxy and stop_on_error, the only case that captures
// build output.
func newCaptureTestEngine(t *testing.T, capture bool) *Engine {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix shell syntax; windows runs commands through powershell")
	}
	t.Chdir(t.TempDir())
	e, err := NewEngine("", nil, true)
	require.NoError(t, err)
	e.config.Proxy.Enabled = capture
	e.config.Build.StopOnError = capture
	return e
}

func TestRunCommandCopyOutputCapturesBoundedTail(t *testing.T) {
	e := newCaptureTestEngine(t, true)
	silenceStdoutStderr(t)

	out, err := e.runCommandCopyOutput(`seq 1 200000; echo END_MARKER; exit 1`, nil)
	require.Error(t, err)
	assert.LessOrEqual(t, len(out), maxCapturedOutputSize)
	assert.Contains(t, out, "END_MARKER")
	// seq emits every integer exactly once, so a standalone line "1" only
	// exists at the head of the stream; its absence proves the oldest bytes
	// were dropped in favor of the tail.
	assert.NotContains(t, out, "\n1\n")
}

func TestRunCommandCopyOutputCapturesStdoutAndStderr(t *testing.T) {
	e := newCaptureTestEngine(t, true)
	silenceStdoutStderr(t)

	out, err := e.runCommandCopyOutput(`echo to-stdout; echo to-stderr >&2; exit 2`, nil)
	require.Error(t, err)
	assert.Contains(t, out, "to-stdout")
	assert.Contains(t, out, "to-stderr")
}

func TestRunCommandCopyOutputDoesNotCaptureWithoutProxy(t *testing.T) {
	e := newCaptureTestEngine(t, false)
	silenceStdoutStderr(t)

	out, err := e.runCommandCopyOutput(`echo hello`, nil)
	require.NoError(t, err)
	assert.Empty(t, out)
}

// A build command that leaves a background process running must not block
// the build until that process exits.
func TestRunCommandCopyOutputDoesNotWaitForBackgroundProcess(t *testing.T) {
	for _, capture := range []bool{false, true} {
		t.Run(map[bool]string{false: "direct", true: "captured"}[capture], func(t *testing.T) {
			e := newCaptureTestEngine(t, capture)
			silenceStdoutStderr(t)

			start := time.Now()
			out, err := e.runCommandCopyOutput(`echo built; sleep 30 &`, nil)
			require.NoError(t, err)
			assert.Less(t, time.Since(start), buildOutputWaitDelay+5*time.Second)
			if capture {
				assert.Contains(t, out, "built")
			}
		})
	}
}

func TestRunCommandCopyOutputCapturedStopsOnCancel(t *testing.T) {
	e := newCaptureTestEngine(t, true)
	silenceStdoutStderr(t)

	stopCh := make(chan struct{})
	time.AfterFunc(200*time.Millisecond, func() { close(stopCh) })

	start := time.Now()
	_, err := e.runCommandCopyOutput(`echo started; sleep 30`, stopCh)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 10*time.Second)
}
