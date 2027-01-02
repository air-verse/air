package runner

import (
	"math"
	"time"

	"github.com/air-verse/air/internal/filenotify"
)

const (
	minPollIntervalMs = 500
	maxPollIntervalMs = math.MaxInt64 / int64(time.Millisecond)
)

func pollInterval(intervalMs int) time.Duration {
	if intervalMs < minPollIntervalMs {
		return minPollIntervalMs * time.Millisecond
	}
	if int64(intervalMs) > maxPollIntervalMs {
		return math.MaxInt64
	}
	return time.Duration(intervalMs) * time.Millisecond
}

func newWatcher(cfg *Config) (filenotify.FileWatcher, error) {
	if !cfg.Build.Poll {
		return filenotify.NewEventWatcher()
	}

	return filenotify.NewPollingWatcher(pollInterval(cfg.Build.PollInterval)), nil
}
