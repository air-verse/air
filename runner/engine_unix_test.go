//go:build unix

package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestStopBinCancelsPendingRerun tests that a bin stopped during rerun_delay is not started again.
// It used to keep running next to the bin of the next build.
func TestStopBinCancelsPendingRerun(t *testing.T) {
	tests := []struct {
		name    string
		stopBin func(engine *Engine)
	}{
		{"during the delay", (*Engine).stopBin},
		{"when the delay ends", func(engine *Engine) {
			// Hold the lock until the delay is over, so that the rerun has to wait behind stopBin.
			engine.mu.Lock()
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				engine.stopBin()
			}()
			time.Sleep(engine.config.rerunDelay() + 200*time.Millisecond)
			engine.mu.Unlock()
			<-stopped
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			chdir(t, tmpDir)
			engine, err := NewEngine("", nil, true)
			require.NoError(t, err)
			engine.config.Log.Silent = true
			engine.config.Build.Entrypoint = entrypoint{}
			engine.config.Build.Bin = `sh -c 'echo x >> runs'`
			engine.config.Build.Rerun = true
			engine.config.Build.RerunDelay = 500

			runs := func() int {
				data, _ := os.ReadFile(filepath.Join(tmpDir, "runs"))
				return len(strings.Fields(string(data)))
			}
			require.NoError(t, engine.runBin())
			require.NoError(t, waitForCondition(t, 5*time.Second, func() bool {
				exited := false
				engine.withLock(func() { exited = engine.binStopCh == nil })
				return exited && runs() == 1
			}, "bin to exit"))

			tt.stopBin(engine)
			require.Never(t, func() bool { return runs() > 1 }, time.Second, 50*time.Millisecond)
		})
	}
}

// TestStopBinAfterRerunWithoutDelay tests that a bin started again with no rerun_delay is stopped.
// The exit of the first run used to clear the stop channel of the second one.
func TestStopBinAfterRerunWithoutDelay(t *testing.T) {
	tmpDir := t.TempDir()
	chdir(t, tmpDir)
	engine, err := NewEngine("", nil, true)
	require.NoError(t, err)
	engine.config.Log.Silent = true
	engine.config.Build.Entrypoint = entrypoint{}
	// The first run exits at once, the second one keeps running.
	engine.config.Build.Bin = `sh -c 'if [ -e ran ]; then echo $$ > pid; exec sleep 60; fi; touch ran'`
	engine.config.Build.Rerun = true
	engine.config.Build.RerunDelay = 0

	require.NoError(t, engine.runBin())
	var pid int
	require.NoError(t, waitForCondition(t, 5*time.Second, func() bool {
		data, _ := os.ReadFile(filepath.Join(tmpDir, "pid"))
		_, err := fmt.Sscan(string(data), &pid)
		return err == nil
	}, "second run"))
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	engine.stopBin()
	require.NoError(t, waitForCondition(t, 5*time.Second, func() bool {
		return syscall.Kill(pid, 0) != nil
	}, "second run to stop"))
}

// TestOverlappingBuildsLeaveOneRunningBin tests that overlapping builds leave exactly one bin
// running, the newest. This is a regression test for issue #947: a superseded build could keep
// running alongside a newer one, and both started a bin.
func TestOverlappingBuildsLeaveOneRunningBin(t *testing.T) {
	tmpDir := t.TempDir()
	chdir(t, tmpDir)
	engine, err := NewEngine("", nil, true)
	require.NoError(t, err)
	engine.config.Log.Silent = true
	// Each build appends one byte to builds. The initial build finishes at once; every later build
	// blocks until released exists. Every build fails, but still starts the bin because
	// stop_on_error is off.
	engine.config.Build.Cmd = `n=$(wc -c < builds 2>/dev/null || echo 0); printf x >> builds; if [ "$n" -gt 0 ]; then while [ ! -e released ]; do sleep 0.01; done; fi; false`
	engine.config.Build.StopOnError = false
	engine.config.Build.Delay = 1
	engine.config.Build.Entrypoint = entrypoint{}
	engine.config.Build.Bin = `sh -c 'echo $$ >> pids; exec sleep 60'`

	builds := func() int {
		data, _ := os.ReadFile(filepath.Join(tmpDir, "builds"))
		return len(data)
	}
	started := func() []int {
		data, _ := os.ReadFile(filepath.Join(tmpDir, "pids"))
		var pids []int
		for _, field := range strings.Fields(string(data)) {
			var pid int
			_, _ = fmt.Sscan(field, &pid)
			pids = append(pids, pid)
		}
		return pids
	}
	alive := func() []int {
		var pids []int
		for _, pid := range started() {
			if syscall.Kill(pid, 0) == nil {
				pids = append(pids, pid)
			}
		}
		return pids
	}
	t.Cleanup(func() {
		for _, pid := range alive() {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	go engine.Run()
	require.NoError(t, waitForCondition(t, 5*time.Second, func() bool { return len(alive()) == 1 }, "first bin"))
	// Start three builds, each one only after the previous one is blocked mid-build, so every
	// build but the last is superseded while it runs.
	for i := 1; i <= 3; i++ {
		engine.eventCh <- buildEvent{filename: "main.go"}
		require.NoError(t, waitForCondition(t, 5*time.Second, func() bool { return builds() == i+1 },
			fmt.Sprintf("build %d to start", i)))
	}
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "released"), nil, 0o644))

	// Only the newest build should start a bin: the first bin plus one more.
	require.NoError(t, waitForCondition(t, 5*time.Second, func() bool { return len(started()) >= 2 }, "newest bin"))
	// buildRun holds buildMu until it has started its bin, so taking it waits for every build.
	engine.buildMu.Lock()
	pids := started()
	engine.buildMu.Unlock()
	require.Len(t, pids, 2, "superseded builds must not start a bin")
	require.NoError(t, waitForCondition(t, 5*time.Second, func() bool {
		got := alive()
		return len(got) == 1 && got[0] == pids[1]
	}, "only the newest bin running"))

	engine.Stop()
	require.NoError(t, waitForEngineState(t, engine, false, 5*time.Second))
	require.NoError(t, waitForCondition(t, 5*time.Second, func() bool { return len(alive()) == 0 }, "bins stopped with the engine"))
}

// TestStopBinWhileBinExits tests that stopBin returns when the bin exits by itself at the same time.
// stopBin used to wait forever for a goroutine that needed the lock stopBin was holding.
func TestStopBinWhileBinExits(t *testing.T) {
	tmpDir := t.TempDir()
	chdir(t, tmpDir)
	engine, err := NewEngine("", nil, true)
	require.NoError(t, err)
	engine.config.Log.Silent = true
	engine.config.Build.Entrypoint = entrypoint{}
	engine.config.Build.Bin = `sh -c 'echo $$ > pid; while [ ! -e released ]; do sleep 0.01; done'`

	require.NoError(t, engine.runBin())
	var pid int
	require.NoError(t, waitForCondition(t, 5*time.Second, func() bool {
		data, _ := os.ReadFile(filepath.Join(tmpDir, "pid"))
		_, err := fmt.Sscan(string(data), &pid)
		return err == nil
	}, "bin to start"))

	// Hold the lock so that stopBin waits for it first and the goroutine that sees the bin exit
	// waits second.
	done := make(chan struct{})
	engine.withLock(func() {
		go func() {
			engine.stopBin()
			close(done)
		}()
		time.Sleep(100 * time.Millisecond)
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "released"), nil, 0o644))
		require.NoError(t, waitForCondition(t, 5*time.Second, func() bool {
			return syscall.Kill(pid, 0) != nil
		}, "bin to exit"))
		time.Sleep(100 * time.Millisecond)
	})

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("stopBin did not return")
	}
}
