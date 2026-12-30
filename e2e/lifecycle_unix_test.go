//go:build e2e && !windows

package e2e

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Ctrl-C must stop air cleanly and take the app down with it.
func TestInterruptStopsAirAndApp(t *testing.T) {
	t.Parallel()
	_, url, air := startHTTPApp(t)

	air.stop()
	assert.Contains(t, air.out.String(), "see you again~")
	requirePortFree(t, strings.TrimPrefix(url, "http://127.0.0.1:"))
}

func TestCleanOnExitAfterWatchingNewDirectory(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t, "httpapp")
	writeFile(t, filepath.Join(dir, ".air.toml"), "[misc]\nclean_on_exit = true\n")
	port := freePort(t)
	air := startAir(t, dir, []string{"PORT=" + port})
	waitForBody(t, "http://127.0.0.1:"+port, "v1")
	tmp := filepath.Join(dir, "tmp")
	require.DirExists(t, tmp)

	require.NoError(t, os.Mkdir(filepath.Join(dir, "incoming"), 0o755))
	air.waitForLogCount(t, "watching incoming", 1)
	air.stop()

	assert.NotContains(t, air.out.String(), "panic:")
	assert.NoDirExists(t, tmp)
}

// startGraceful starts air on the graceful fixture with the given [build]
// settings. The app writes to the returned marker file only if it shuts down
// gracefully, after shutdownDelay.
func startGraceful(t *testing.T, buildCfg string, shutdownDelay time.Duration) (dir, url, marker string) {
	t.Helper()
	dir = copyFixture(t, "graceful")
	writeFile(t, filepath.Join(dir, ".air.toml"), "[build]\n"+buildCfg)
	marker = filepath.Join(t.TempDir(), "marker")
	port := freePort(t)
	url = "http://127.0.0.1:" + port
	startAir(t, dir, []string{
		"PORT=" + port,
		"MARKER_FILE=" + marker,
		"SHUTDOWN_DELAY_MS=" + strconv.FormatInt(shutdownDelay.Milliseconds(), 10),
	})
	waitForBody(t, url, "v1")
	return dir, url, marker
}

func TestSendInterruptAllowsGracefulShutdown(t *testing.T) {
	t.Parallel()
	dir, url, marker := startGraceful(t, "send_interrupt = true\nkill_delay = 5000\n", time.Second)

	replaceInFile(t, filepath.Join(dir, "main.go"), `"v1"`, `"v2"`)
	waitForBody(t, url, "v2")

	b, err := os.ReadFile(marker)
	require.NoError(t, err, "old app did not shut down gracefully")
	assert.Equal(t, "graceful\n", string(b))
}

// Without send_interrupt the old app is killed right away.
func TestWithoutSendInterruptAppIsKilled(t *testing.T) {
	t.Parallel()
	dir, url, marker := startGraceful(t, "", 0)

	replaceInFile(t, filepath.Join(dir, "main.go"), `"v1"`, `"v2"`)
	waitForBody(t, url, "v2")
	assert.NoFileExists(t, marker)
}

// If the app needs longer than kill_delay to shut down, it is killed.
func TestKillDelayExpiresThenKills(t *testing.T) {
	t.Parallel()
	shutdown := 1500 * time.Millisecond
	dir, url, marker := startGraceful(t, "send_interrupt = true\nkill_delay = 300\n", shutdown)

	replaceInFile(t, filepath.Join(dir, "main.go"), `"v1"`, `"v2"`)
	waitForBody(t, url, "v2")
	// Wait past the app's own shutdown delay: if it was not killed, the
	// marker shows up by then.
	time.Sleep(shutdown + quietPeriod)
	assert.NoFileExists(t, marker)
}

// pre_cmd runs before every build and post_cmd runs once when air exits.
func TestPreAndPostCmd(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t, "httpapp")
	writeFile(t, filepath.Join(dir, ".air.toml"), `
[build]
  pre_cmd = ["echo pre >> events.log"]
  post_cmd = ["echo post >> events.log"]
`)
	port := freePort(t)
	url := "http://127.0.0.1:" + port
	air := startAir(t, dir, []string{"PORT=" + port})
	waitForBody(t, url, "v1")

	replaceInFile(t, filepath.Join(dir, "main.go"), `"v1"`, `"v2"`)
	waitForBody(t, url, "v2")
	air.stop()

	b, err := os.ReadFile(filepath.Join(dir, "events.log"))
	require.NoError(t, err)
	assert.Equal(t, []string{"pre", "pre", "post"}, strings.Fields(string(b)))
}
