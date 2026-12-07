//go:build e2e

package e2e

import (
	"path/filepath"
	"testing"
)

// startHTTPApp copies the httpapp fixture, starts air on it with default
// settings, and waits until the first build is served.
func startHTTPApp(t *testing.T) (dir, url string, air *airProcess) {
	t.Helper()
	dir = copyFixture(t, "httpapp")
	port := freePort(t)
	url = "http://127.0.0.1:" + port
	air = startAir(t, dir, []string{"PORT=" + port})
	waitForBody(t, url, "v1")
	return dir, url, air
}

func TestEditTriggersRebuild(t *testing.T) {
	t.Parallel()
	dir, url, _ := startHTTPApp(t)

	replaceInFile(t, filepath.Join(dir, "main.go"), `"v1"`, `"v2"`)
	waitForBody(t, url, "v2")
}

// Editors like vim and GoLand save by writing a temp file and renaming it.
// The second save checks that the watch survives the first rename.
func TestAtomicSaveTriggersRebuild(t *testing.T) {
	t.Parallel()
	dir, url, _ := startHTTPApp(t)
	main := filepath.Join(dir, "main.go")

	atomicReplaceInFile(t, main, `"v1"`, `"v2"`)
	waitForBody(t, url, "v2")

	atomicReplaceInFile(t, main, `"v2"`, `"v3"`)
	waitForBody(t, url, "v3")
}

// With the default stop_on_error = false, a broken build restarts the last
// good binary, so the old version is served again. Fixing the code must bring
// the new version up. The app may be briefly down while air restarts it (and
// on Windows it is stopped before building), so wait instead of checking once.
func TestBuildErrorServesOldVersion(t *testing.T) {
	t.Parallel()
	dir, url, air := startHTTPApp(t)
	main := filepath.Join(dir, "main.go")

	replaceInFile(t, main, `const msg = "v1"`, `const msg = "v1" +`)
	air.waitForLogCount(t, "failed to build", 1)
	waitForBody(t, url, "v1")

	replaceInFile(t, main, `const msg = "v1" +`, `const msg = "v2"`)
	waitForBody(t, url, "v2")
}

// With stop_on_error = true, a broken build must stop the running app, and
// fixing the code must bring the new version up.
func TestStopOnErrorStopsApp(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t, "httpapp")
	port := freePort(t)
	url := "http://127.0.0.1:" + port
	air := startAir(t, dir, []string{"PORT=" + port}, "--build.stop_on_error", "true")
	waitForBody(t, url, "v1")
	main := filepath.Join(dir, "main.go")

	replaceInFile(t, main, `const msg = "v1"`, `const msg = "v1" +`)
	air.waitForLogCount(t, "failed to build", 1)
	waitForBody(t, url, "")

	replaceInFile(t, main, `const msg = "v1" +`, `const msg = "v2"`)
	waitForBody(t, url, "v2")
}
