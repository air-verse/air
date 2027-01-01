//go:build e2e

// Package e2e runs the real air binary against small projects and checks
// what a user would see: rebuilds, served responses, and CLI behavior.
//
// Run with: go test -tags e2e ./e2e/...
package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// airBin is the path of the air binary built once for the whole package.
var airBin string

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "air-e2e-bin")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create bin dir: %v\n", err)
		return 1
	}
	defer os.RemoveAll(dir)

	airBin = filepath.Join(dir, "air")
	if runtime.GOOS == "windows" {
		airBin += ".exe"
	}
	if err := buildAir(airBin); err != nil {
		fmt.Fprintf(os.Stderr, "build air: %v\n", err)
		return 1
	}
	code := m.Run()
	coverDir := os.Getenv("GOCOVERDIR")
	if code != 0 || coverDir == "" {
		return code
	}

	dirs, err := filepath.Glob(filepath.Join(dir, "cov-*"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "find coverage directories: %v\n", err)
		return 1
	}
	if len(dirs) > 0 {
		merge := exec.Command("go", "tool", "covdata", "merge", "-i="+strings.Join(dirs, ","), "-o="+coverDir)
		if out, err := merge.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "merge coverage: %v\n%s", err, out)
			return 1
		}
	}
	return 0
}

// buildAir builds air to bin, passing any extra args to go build.
func buildAir(bin string, extra ...string) error {
	args := append([]string{"build", "-o", bin}, extra...)
	if os.Getenv("GOCOVERDIR") != "" {
		// Instrument Air itself so child processes report their own coverage.
		args = append(args, "-cover", "-covermode=atomic")
	}
	cmd := exec.Command("go", append(args, ".")...)
	cmd.Dir = ".."
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
