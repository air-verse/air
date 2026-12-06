//go:build e2e

package e2e

import (
	"bytes"
	"context"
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

// airProcess is a running air instance with its combined output.
type airProcess struct {
	out  *syncBuffer
	stop func()
}

// startAir starts air in dir and stops it when the test ends. On failure the
// full air output is logged to make CI failures debuggable.
func startAir(t *testing.T, dir string, env []string, args ...string) *airProcess {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, airBin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	out := &syncBuffer{}
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.Cancel = func() error { return stopProcess(cmd) }
	cmd.WaitDelay = stopTimeout
	require.NoError(t, cmd.Start())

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
	return &airProcess{out: out, stop: stop}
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

// freePort returns a TCP port that was free a moment ago.
func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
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
