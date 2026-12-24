//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// quietPeriod is how long to wait when checking that something does NOT
// happen. It must be longer than the build delay used in these tests.
const quietPeriod = 2 * time.Second

// An edit that lands while a build is running must cancel that build, so
// only the build for the latest content starts the app, and no extra
// process is left behind.
func TestEditDuringBuildEndsOnLatestVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		// The canceled build keeps compiling next to the new one (#938). On
		// Windows both write tmp\main.exe and the final run can fail.
		t.Skip("overlapping builds race on Windows, see #938")
	}
	t.Parallel()
	dir := copyFixture(t, "httpapp")
	// Block the build in pre_cmd until the file "release" exists.
	hold := "while [ ! -f release ]; do sleep 0.05; done"
	writeFile(t, filepath.Join(dir, ".air.toml"), fmt.Sprintf(`
[build]
  delay = 100
  pre_cmd = [%q]
`, hold))
	release := filepath.Join(dir, "release")
	writeFile(t, release, "")
	port := freePort(t)
	url := "http://127.0.0.1:" + port
	air := startAir(t, dir, []string{"PORT=" + port})
	waitForBody(t, url, "v1")
	main := filepath.Join(dir, "main.go")
	held := "> " + hold

	// Hold the next build, then edit while it is running.
	require.NoError(t, os.Remove(release))
	replaceInFile(t, main, `"v1"`, `"v2"`)
	air.waitForLogCount(t, held, 2)
	replaceInFile(t, main, `"v2"`, `"v3"`)
	air.waitForLogCount(t, held, 3)

	writeFile(t, release, "")
	waitForBody(t, url, "v3")
	assert.Equal(t, 2, air.logCount("running..."), "the canceled build must not start the app")

	// After air exits, nothing it started may still hold the port.
	air.stop()
	requirePortFree(t, port)
}

// Changes air is configured to ignore must not trigger a build. A real edit
// afterwards proves the watcher is alive and gives an exact build count.
func TestIgnoredChangesDoNotRebuild(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t, "httpapp")
	writeFile(t, filepath.Join(dir, ".air.toml"), `
[build]
  delay = 100
  exclude_dir = ["tmp", "generated"]
  exclude_unchanged = true
`)
	// Create the excluded dir up front so the test is about exclude_dir,
	// not about how new directories are picked up.
	require.NoError(t, os.Mkdir(filepath.Join(dir, "generated"), 0o755))
	port := freePort(t)
	url := "http://127.0.0.1:" + port
	air := startAir(t, dir, []string{"PORT=" + port})
	waitForBody(t, url, "v1")
	main := filepath.Join(dir, "main.go")

	writeFile(t, filepath.Join(dir, "generated", "ignored.go"), "package generated\n")
	writeFile(t, filepath.Join(dir, "notes.md"), "not a watched extension\n")
	writeFile(t, filepath.Join(dir, "main_test.go"), "package main\n")
	src, err := os.ReadFile(main)
	require.NoError(t, err)
	writeFile(t, main, string(src))
	air.waitForLogCount(t, "skipping main.go because contents unchanged", 1)
	time.Sleep(quietPeriod)

	replaceInFile(t, main, `"v1"`, `"v2"`)
	waitForBody(t, url, "v2")

	assert.Equal(t, 2, air.logCount("building..."), "only the real edit should rebuild")
	out := air.out.String()
	assert.NotContains(t, out, "ignored.go has changed")
	assert.NotContains(t, out, "notes.md has changed")
	assert.NotContains(t, out, "main_test.go has changed")
}

// With exclude_unchanged, going back to earlier contents must rebuild when the
// last build saw something else.
func TestExcludeUnchangedRebuildsAfterRevert(t *testing.T) {
	start := func(t *testing.T, args ...string) (main, url string, air *airProcess) {
		dir := copyFixture(t, "httpapp")
		writeFile(t, filepath.Join(dir, ".air.toml"), "[build]\n  delay = 1000\n  exclude_unchanged = true\n")
		port := freePort(t)
		url = "http://127.0.0.1:" + port
		air = startAir(t, dir, []string{"PORT=" + port}, args...)
		waitForBody(t, url, "v1")
		return filepath.Join(dir, "main.go"), url, air
	}

	t.Run("restore a deleted file", func(t *testing.T) {
		t.Parallel()
		main, url, air := start(t)
		src, err := os.ReadFile(main)
		require.NoError(t, err)

		require.NoError(t, os.Remove(main))
		air.waitForLogCount(t, "failed to build", 1)
		writeFile(t, main, string(src))
		air.waitForLogCount(t, "building...", 3)
		waitForBody(t, url, "v1")
	})

	t.Run("undo the second of two quick saves", func(t *testing.T) {
		t.Parallel()
		main, url, air := start(t, "-d")

		replaceInFile(t, main, `"v1"`, `"v2"`)
		// Air has seen the first save and now waits for the build delay.
		air.waitForLogCount(t, "stored checksum for main.go", 1)
		replaceInFile(t, main, `"v2"`, `"v3"`)
		waitForBody(t, url, "v3")
		assert.Equal(t, 2, air.logCount("building..."), "both saves belong to one build")

		replaceInFile(t, main, `"v3"`, `"v2"`)
		waitForBody(t, url, "v2")
	})
}

// A directory created after air starts must be watched too.
func TestNewDirectoryIsWatched(t *testing.T) {
	t.Parallel()
	dir, url, _ := startHTTPApp(t)

	msg := filepath.Join(dir, "sub", "msg.go")
	writeFile(t, msg, "package sub\n\nconst Msg = \"v2\"\n")
	// Switch main.go to the new package in one write, so no broken
	// intermediate state gets built.
	main := filepath.Join(dir, "main.go")
	src, err := os.ReadFile(main)
	require.NoError(t, err)
	writeFile(t, main, strings.NewReplacer(
		`"os"`, "\"os\"\n\n\t\"httpapp/sub\"",
		`const msg = "v1"`, `const msg = sub.Msg`,
	).Replace(string(src)))
	waitForBody(t, url, "v2")

	// Editing only the new file proves its directory is watched.
	replaceInFile(t, msg, `"v2"`, `"v3"`)
	waitForBody(t, url, "v3")
}

// A populated directory can arrive as one rename, with no file create event
// for Air to receive before it starts watching that directory.
func TestNewPopulatedDirectoryTriggersRebuild(t *testing.T) {
	for _, excludeUnchanged := range []bool{false, true} {
		t.Run(fmt.Sprintf("exclude_unchanged=%t", excludeUnchanged), func(t *testing.T) {
			t.Parallel()
			dir := copyFixture(t, "httpapp")
			writeFile(t, filepath.Join(dir, ".air.toml"), fmt.Sprintf(`
[build]
  delay = 100
  exclude_unchanged = %t
`, excludeUnchanged))

			// Stage a complete package outside the watched project, on the
			// same filesystem, so no in-directory write can wake the watcher.
			staged := t.TempDir()
			writeFile(t, filepath.Join(staged, "msg.go"), "package sub\n")
			port := freePort(t)
			url := "http://127.0.0.1:" + port
			air := startAir(t, dir, []string{"PORT=" + port})
			waitForBody(t, url, "v1")

			require.NoError(t, os.Rename(staged, filepath.Join(dir, "sub")))
			air.waitForLogCount(t, "building...", 2)
			air.waitForLogCount(t, "running...", 2)
		})
	}
}
