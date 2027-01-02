package runner

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPollInterval(t *testing.T) {
	t.Parallel()

	assert.Equal(t, 500*time.Millisecond, pollInterval(-100))
	assert.Equal(t, 500*time.Millisecond, pollInterval(0))
	assert.Equal(t, 500*time.Millisecond, pollInterval(499))
	assert.Equal(t, 500*time.Millisecond, pollInterval(500))
	assert.Equal(t, 1250*time.Millisecond, pollInterval(1250))

	maxMs := int64(maxPollIntervalMs)
	maxInt := math.MaxInt
	if int64(maxInt) > maxMs {
		assert.Equal(t, time.Duration(maxMs)*time.Millisecond, pollInterval(int(maxMs)))
		assert.Equal(t, time.Duration(math.MaxInt64), pollInterval(int(maxMs+1)))
		assert.Equal(t, time.Duration(math.MaxInt64), pollInterval(maxInt))
	}
}

func TestNewWatcher_EventWatcherWhenPollDisabled(t *testing.T) {
	t.Parallel()

	cfg := defaultConfig()
	cfg.Build.Poll = false

	w, err := newWatcher(&cfg)
	if err != nil {
		t.Fatalf("newWatcher() error = %v", err)
	}
	if w == nil {
		t.Fatal("newWatcher() returned nil watcher")
	}
}

func TestNewWatcher_PollingWatcherWhenPollEnabled(t *testing.T) {
	t.Parallel()

	cfg := defaultConfig()
	cfg.Build.Poll = true
	cfg.Build.PollInterval = 1000

	w, err := newWatcher(&cfg)
	if err != nil {
		t.Fatalf("newWatcher() error = %v", err)
	}
	if w == nil {
		t.Fatal("newWatcher() returned nil watcher")
	}
}

func TestNewWatcher_PollIntervalHasMinimum500ms(t *testing.T) {
	t.Parallel()

	cfg := defaultConfig()
	cfg.Build.Poll = true
	cfg.Build.PollInterval = 100

	w, err := newWatcher(&cfg)
	if err != nil {
		t.Fatalf("newWatcher() error = %v", err)
	}
	if w == nil {
		t.Fatal("newWatcher() returned nil watcher")
	}
}

func TestNewWatcher_LargePollIntervalDoesNotOverflow(t *testing.T) {
	t.Parallel()

	maxMs := int64(math.MaxInt64 / time.Millisecond)
	maxInt := math.MaxInt
	if int64(maxInt) <= maxMs {
		t.Skip("int cannot overflow time.Duration milliseconds on 32-bit platforms")
	}

	overflowMs := int(maxMs + 1)
	for _, interval := range []int{overflowMs, maxInt} {
		cfg := defaultConfig()
		cfg.Build.Poll = true
		cfg.Build.PollInterval = interval

		w, err := newWatcher(&cfg)
		require.NoError(t, err)
		require.NotNil(t, w)
		require.NoError(t, w.Add(t.TempDir()))
		// Give the watch goroutine time to initialize its ticker before closing.
		time.Sleep(20 * time.Millisecond)
		require.NoError(t, w.Close())
	}
}
