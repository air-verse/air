//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	// waitTimeout is generous because file watching on macOS and Windows
	// runners can be slow, and each step includes a full go build.
	waitTimeout  = 60 * time.Second
	pollInterval = 200 * time.Millisecond
	stopTimeout  = 10 * time.Second
)

// syncBuffer is a bytes.Buffer that is safe for concurrent writes and reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// airProcess is a running air instance. out holds stdout and stderr
// interleaved; stdout and stderr hold each stream on its own.
type airProcess struct {
	out    *syncBuffer
	stdout *syncBuffer
	stderr *syncBuffer
	stop   func()
}

// Parallel Air processes can race to rename the same coverage metadata
// file on Windows. Give each one its own directory until TestMain merges them.
func airEnv(t *testing.T, env []string) []string {
	t.Helper()
	env = append(os.Environ(), env...)
	if os.Getenv("GOCOVERDIR") != "" {
		dir, err := os.MkdirTemp(filepath.Dir(airBin), "cov-")
		require.NoError(t, err)
		env = append(env, "GOCOVERDIR="+dir)
	}
	return env
}

// startAir starts air in dir and stops it when the test ends. On failure the
// full air output is logged to make CI failures debuggable.
func startAir(t *testing.T, dir string, env []string, args ...string) *airProcess {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, airBin, args...)
	cmd.Dir = dir
	cmd.Env = airEnv(t, env)
	out, stdout, stderr := &syncBuffer{}, &syncBuffer{}, &syncBuffer{}
	cmd.Stdout = io.MultiWriter(out, stdout)
	cmd.Stderr = io.MultiWriter(out, stderr)
	cmd.WaitDelay = stopTimeout
	require.NoError(t, startProcess(t, cmd))

	stop := sync.OnceFunc(func() {
		cancel()
		_ = cmd.Wait()
	})
	t.Cleanup(func() {
		stop()
		if t.Failed() {
			t.Logf("air output:\n%s", out.String())
		}
	})
	return &airProcess{out: out, stdout: stdout, stderr: stderr, stop: stop}
}

// airResult is the outcome of an air command that is expected to exit.
type airResult struct {
	stdout   string
	stderr   string
	exitCode int
}

// runAir runs air to completion in dir. It fails the test if air does not
// exit within waitTimeout, e.g. because it started watching unexpectedly.
func runAir(t *testing.T, dir string, env []string, args ...string) airResult {
	t.Helper()
	return runAirBin(t, airBin, dir, env, args...)
}

// runAirBin does the same as runAir with the air binary at bin.
func runAirBin(t *testing.T, bin, dir string, env []string, args ...string) airResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = airEnv(t, env)
	cmd.WaitDelay = stopTimeout
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := startProcess(t, cmd)
	if err == nil {
		err = cmd.Wait()
	}
	require.NoError(t, ctx.Err(), "air did not exit; output:\n%s%s", stdout.String(), stderr.String())
	res := airResult{stdout: stdout.String(), stderr: stderr.String()}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.exitCode = exitErr.ExitCode()
	} else {
		require.NoError(t, err)
	}
	return res
}

// logCount returns how many times substr appears in the output so far.
func (p *airProcess) logCount(substr string) int {
	return strings.Count(p.out.String(), substr)
}

// waitForLogCount waits until substr appears at least n times in the output.
func (p *airProcess) waitForLogCount(t *testing.T, substr string, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		return p.logCount(substr) >= n
	}, waitTimeout, pollInterval, "want %d occurrence(s) of %q in air output", n, substr)
}

// copyFixture copies testdata/<name> into a fresh temp dir and returns it.
func copyFixture(t *testing.T, name string) string {
	t.Helper()
	dst := t.TempDir()
	require.NoError(t, os.CopyFS(dst, os.DirFS(filepath.Join("testdata", name))))
	return dst
}

const maxPortAttempts = 100

// handedOutPorts holds every port freePort has returned.
var handedOutPorts sync.Map

// freePort returns a TCP port that was free a moment ago. The OS may offer a
// port again as soon as it is closed, so ports already handed out are skipped:
// an app and a proxy, or two parallel tests, must not share one.
func freePort(t *testing.T) string {
	t.Helper()
	port := uniquePort(&handedOutPorts, func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
		require.NoError(t, l.Close())
		return port
	})
	require.NotEmpty(t, port, "no unused loopback port after %d attempts", maxPortAttempts)
	return port
}

func uniquePort(ports *sync.Map, next func() string) string {
	for range maxPortAttempts {
		port := next()
		if _, used := ports.LoadOrStore(port, true); !used {
			return port
		}
	}
	return ""
}

func TestUniquePort(t *testing.T) {
	var ports sync.Map
	ports.Store("1234", true)
	candidates := []string{"1234", "4321"}
	port := uniquePort(&ports, func() string {
		port := candidates[0]
		candidates = candidates[1:]
		return port
	})
	require.Equal(t, "4321", port)

	attempts := 0
	port = uniquePort(&ports, func() string {
		attempts++
		require.LessOrEqual(t, attempts, maxPortAttempts)
		return "4321"
	})
	require.Empty(t, port)
	require.Equal(t, maxPortAttempts, attempts)
}

// requirePortFree waits until nothing listens on port, e.g. to prove that no
// app process outlived air.
func requirePortFree(t *testing.T, port string) {
	t.Helper()
	require.Eventually(t, func() bool {
		l, err := net.Listen("tcp", "127.0.0.1:"+port)
		if err != nil {
			return false
		}
		_ = l.Close()
		return true
	}, stopTimeout, pollInterval, "port %s still in use", port)
}

var httpClient = &http.Client{Timeout: 2 * time.Second}

// httpBody returns the response body, or "" if the request fails.
func httpBody(url string) string {
	resp, err := httpClient.Get(url)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return ""
	}
	return string(b)
}

// waitForBody waits until GET url returns exactly want.
func waitForBody(t *testing.T, url, want string) {
	t.Helper()
	require.Eventually(t, func() bool {
		return httpBody(url) == want
	}, waitTimeout, pollInterval, "want body %q from %s", want, url)
}

// writeFile writes content to path, creating parent dirs as needed.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

// replaceInFile rewrites path with from replaced by to, in place.
func replaceInFile(t *testing.T, path, from, to string) {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(b), from)
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(b), from, to, 1)), 0o644))
}

// atomicReplaceInFile does the same as replaceInFile but writes a temp file
// and renames it over path, the way many editors save.
func atomicReplaceInFile(t *testing.T, path, from, to string) {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(b), from)
	tmp := path + ".tmp"
	require.NoError(t, os.WriteFile(tmp, []byte(strings.Replace(string(b), from, to, 1)), 0o644))
	require.NoError(t, os.Rename(tmp, path))
}

// exe appends the platform executable suffix.
func exe(path string) string {
	if runtime.GOOS == "windows" {
		return path + ".exe"
	}
	return path
}
