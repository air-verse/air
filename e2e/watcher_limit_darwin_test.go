//go:build e2e

package e2e

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// Air must report the error and exit if the OS refuses to create a file watcher. This runs only on
// macOS: on Linux the Go runtime itself needs more descriptors than the watcher and aborts first.
func TestWatcherCreationFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// With a missing root, air also exits if the limit is high enough to create the watcher.
	// An absolute tmp_dir keeps air from creating the root along with it.
	writeFile(t, filepath.Join(dir, ".air.toml"), fmt.Sprintf(
		"root = %q\ntmp_dir = %q\n", filepath.Join(dir, "missing"), dir))

	// Only the error from creating the watcher is logged without an operation or a path.
	want := regexp.MustCompile(`(?m)^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} too many open files$`)
	// The exact limit depends on the Go version, so lower it until creating the watcher fails.
	for limit := 16; limit > 3; limit-- {
		res := runAirBin(t, "/bin/sh", dir, nil, "-c", `ulimit -n "$0" && exec "$1"`, strconv.Itoa(limit), airBin)
		if want.MatchString(res.stderr) {
			require.Equal(t, 1, res.exitCode)
			return
		}
	}
	t.Fatal("no descriptor limit made creating the watcher fail")
}
