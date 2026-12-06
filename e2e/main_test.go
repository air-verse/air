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
	cmd := exec.Command("go", "build", "-o", airBin, ".")
	cmd.Dir = ".."
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "build air: %v\n", err)
		return 1
	}
	return m.Run()
}
