//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// proxyApp is the webapp fixture running behind air's live-reload proxy.
type proxyApp struct {
	dir      string
	appURL   string // the app itself
	proxyURL string // air's proxy in front of it
	air      *airProcess
}

// startProxyApp starts air with the proxy enabled. extra is added to the
// [build] section.
func startProxyApp(t *testing.T, extra string) proxyApp {
	t.Helper()
	dir := copyFixture(t, "webapp")
	appPort, proxyPort := freePort(t), freePort(t)
	writeFile(t, filepath.Join(dir, ".air.toml"), fmt.Sprintf(`
[build]
%s
[proxy]
  enabled = true
  proxy_port = %s
  app_port = %s
  app_start_timeout = 30000
`, extra, proxyPort, appPort))
	air := startAir(t, dir, []string{"PORT=" + appPort})
	p := proxyApp{
		dir:      dir,
		appURL:   "http://127.0.0.1:" + appPort,
		proxyURL: "http://127.0.0.1:" + proxyPort,
		air:      air,
	}
	waitForBodyContains(t, p.proxyURL+"/", "<p>v1</p>")
	return p
}

// waitForBodyContains waits until GET url returns a body containing want.
func waitForBodyContains(t *testing.T, url, want string) {
	t.Helper()
	require.Eventually(t, func() bool {
		return strings.Contains(httpBody(url), want)
	}, waitTimeout, pollInterval, "want body containing %q from %s", want, url)
}

// The reload script is injected into HTML pages, including compressed ones,
// and nothing else is touched.
func TestProxyInjectsReloadScript(t *testing.T) {
	t.Parallel()
	p := startProxyApp(t, "")

	html := httpBody(p.proxyURL + "/")
	assert.Contains(t, html, "<p>v1</p>")
	assert.Contains(t, html, "/__air_internal/")

	gz := httpBody(p.proxyURL + "/gzip")
	assert.Contains(t, gz, "<p>v1</p>")
	assert.Contains(t, gz, "/__air_internal/")

	assert.Equal(t, httpBody(p.appURL+"/json"), httpBody(p.proxyURL+"/json"))
}

// Browsers subscribe to the SSE endpoint. A rebuild must send "reload", and a
// failed build with stop_on_error must send "build-failed".
func TestProxyLiveReloadEvents(t *testing.T) {
	t.Parallel()
	p := startProxyApp(t, "  stop_on_error = true")

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.proxyURL+"/__air_internal/sse", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	events := &syncBuffer{}
	go func() { _, _ = io.Copy(events, resp.Body) }()

	main := filepath.Join(p.dir, "main.go")
	replaceInFile(t, main, `const msg = "v1"`, `const msg = "v2"`)
	require.Eventually(t, func() bool {
		return strings.Contains(events.String(), "event: reload")
	}, waitTimeout, pollInterval, "no reload event")

	replaceInFile(t, main, `const msg = "v2"`, `const msg = "v2" +`)
	require.Eventually(t, func() bool {
		return strings.Contains(events.String(), "event: build-failed")
	}, waitTimeout, pollInterval, "no build-failed event")
	// The event carries the compiler output so the browser overlay can show it.
	assert.Contains(t, events.String(), "syntax error")
}

// A POST sent while the app is down must be held by the proxy and reach the
// new app with its body intact once it is back. Here the failed attempts are
// refused at connect time; retries after a dropped connection (#946) are
// covered by unit tests in runner/proxy_test.go.
func TestProxyHoldsPostUntilAppIsBack(t *testing.T) {
	t.Parallel()
	p := startProxyApp(t, "  stop_on_error = true")
	main := filepath.Join(p.dir, "main.go")

	// Break the build so the app is down, then send the request.
	replaceInFile(t, main, `const msg = "v1"`, `const msg = "v1" +`)
	waitForBody(t, p.appURL+"/echo", "")

	type result struct {
		body string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		client := &http.Client{Timeout: waitTimeout}
		resp, err := client.Post(p.proxyURL+"/echo", "text/plain", strings.NewReader("hello"))
		if err != nil {
			done <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		done <- result{body: string(b), err: err}
	}()

	// Give the proxy time to fail at least one attempt before the app is back.
	time.Sleep(500 * time.Millisecond)
	replaceInFile(t, main, `const msg = "v1" +`, `const msg = "v2"`)

	select {
	case res := <-done:
		require.NoError(t, res.err)
		assert.Equal(t, "v2 POST hello", res.body)
	case <-time.After(waitTimeout):
		t.Fatal("proxied POST did not complete")
	}
}

// Streaming responses must be forwarded as they arrive, not buffered.
func TestProxyStreamsWithoutBuffering(t *testing.T) {
	t.Parallel()
	p := startProxyApp(t, "")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.proxyURL+"/stream", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })

	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	require.NoError(t, err, "first event was not delivered while the stream is open")
	assert.Equal(t, "data: first\n", line)
}

// Hop-by-hop headers from the app must not be forwarded.
func TestProxyStripsHopByHopHeaders(t *testing.T) {
	t.Parallel()
	p := startProxyApp(t, "")

	get := func(url string) http.Header {
		resp, err := httpClient.Get(url)
		require.NoError(t, err)
		defer resp.Body.Close()
		return resp.Header
	}
	direct := get(p.appURL + "/headers")
	require.Equal(t, "Basic", direct.Get("Proxy-Authenticate"), "fixture must send the header")

	proxied := get(p.proxyURL + "/headers")
	assert.Equal(t, "kept", proxied.Get("X-App"))
	assert.Empty(t, proxied.Get("Proxy-Authenticate"))
	assert.Empty(t, proxied.Get("Keep-Alive"))
}
