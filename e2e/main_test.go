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
	args := []string{"build", "-o", airBin}
	if os.Getenv("GOCOVERDIR") != "" {
		// Instrument Air itself so child processes report their own coverage.
		args = append(args, "-cover", "-covermode=atomic")
	}
	cmd := exec.Command("go", append(args, ".")...)
	cmd.Dir = ".."
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "build air: %v\n", err)
		return 1
	}
	if os.Getenv("GOCOVERDIR") != "" {
		// Write the shared coverage metadata file before parallel tests start.
		// Later processes reuse it; on Windows, racing to create it fails.
		if out, err := exec.Command(airBin, "-v").CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "write coverage metadata: %v\n%s", err, out)
			return 1
		}
	}
	return m.Run()
}
