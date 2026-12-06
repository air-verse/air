//go:build e2e

package e2e

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Build settings passed as flags must work without any .air.toml.
func TestBuildFlagsWithoutConfigFile(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t, "httpapp")
	require.NoFileExists(t, filepath.Join(dir, ".air.toml"))
	port := freePort(t)
	url := "http://127.0.0.1:" + port

	bin := exe("./out/app")
	startAir(t, dir, []string{"PORT=" + port},
		"--build.cmd", "go build -o "+bin+" .",
		"--build.entrypoint", bin,
	)
	waitForBody(t, url, "v1")
	assert.FileExists(t, filepath.Join(dir, bin))
}
