package runner

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type reloader struct {
	subCh    chan struct{}
	reloadCh chan StreamMessage
}

func (r *reloader) AddSubscriber() *Subscriber {
	r.subCh <- struct{}{}
	return &Subscriber{msgCh: r.reloadCh}
}

func (r *reloader) RemoveSubscriber(_ int32) {
	close(r.subCh)
}

func (r *reloader) Reload()                    {}
func (r *reloader) BuildFailed(BuildFailedMsg) {}
func (r *reloader) Stop()                      {}

var proxyPort = 8090

func getServerPort(t *testing.T, srv *httptest.Server) int {
	mockURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(mockURL.Port())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestProxyBindAddress(t *testing.T) {
	for _, tc := range []struct {
		name string
		bind string
		want string
	}{
		{"omitted", "", "127.0.0.1:8090"},
		{"empty", `bind = ""`, "127.0.0.1:8090"},
		{"wildcard", `bind = "0.0.0.0"`, "0.0.0.0:8090"},
		{"IPv6", `bind = "::1"`, "[::1]:8090"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".air.toml")
			data := "[proxy]\nenabled = true\nproxy_port = 8090\n" + tc.bind
			require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
			cfg, err := readConfig(path)
			require.NoError(t, err)
			assert.Equal(t, tc.want, NewProxy(&cfg.Proxy).server.Addr)
		})
	}
}

func TestProxy_run(t *testing.T) {
	_ = os.Unsetenv(airWd)
	cfg := &cfgProxy{
		Enabled:   true,
		ProxyPort: 0,
		AppPort:   2222,
	}
	proxy := NewProxy(cfg)
	if proxy.config == nil {
		t.Fatal("config should not be nil")
	}
	assert.Equal(t, "127.0.0.1:0", proxy.server.Addr)
	done := make(chan struct{})
	go func() {
		defer close(done)
		proxy.Run()
	}()
	if err := proxy.Stop(); err != nil {
		t.Errorf("failed stopping the proxy: %v", err)
	}
	<-done
}

func TestProxyReportsListeningAddress(t *testing.T) {
	proxy := NewProxy(&cfgProxy{ProxyPort: 0})
	exit := &testExiter{t: t, expectCode: 1}
	var listening net.Addr
	proxy.run(func(addr net.Addr) {
		listening = addr
		require.NoError(t, proxy.Stop())
	}, exit)

	require.False(t, exit.called)
	require.IsType(t, &net.TCPAddr{}, listening)
	addr := listening.(*net.TCPAddr)
	assert.True(t, addr.IP.IsLoopback())
	assert.Positive(t, addr.Port)
}

func TestProxy_handler(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "app got %s %s", r.Method, r.RequestURI)
	}))
	defer srv.Close()
	proxy := NewProxy(&cfgProxy{AppPort: getServerPort(t, srv)})

	tests := []struct {
		name   string
		method string
		target string
		want   string
	}{
		{"plain path", http.MethodGet, "/a/b?q=1", "app got GET /a/b?q=1"},
		{"URL inside the path", http.MethodGet, "/fetch/https://example.com/x.png", "app got GET /fetch/https://example.com/x.png"},
		{"leading double slash", http.MethodGet, "//a", "app got GET //a"},
		{"dot segments", http.MethodPost, "/a/../b", "app got POST /a/../b"},
		{"unknown internal path", http.MethodGet, "/__air_internal/other", "app got GET /__air_internal/other"},
		{"worker script", http.MethodGet, "/__air_internal/worker.js", WorkerScript},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "/", nil)
			var err error
			req.RequestURI = tt.target
			req.URL, err = url.ParseRequestURI(tt.target)
			require.NoError(t, err)

			rec := httptest.NewRecorder()
			proxy.server.Handler.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, tt.want, rec.Body.String())
		})
	}
}

func TestProxy_handler_DoubleSlashPost(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		fmt.Fprintf(w, "app got %s %s %s", r.Method, r.RequestURI, body)
	}))
	defer app.Close()
	proxy := NewProxy(&cfgProxy{AppPort: getServerPort(t, app)})
	front := httptest.NewServer(proxy.server.Handler)
	defer front.Close()

	resp, err := http.Post(front.URL+"/fetch/https://example.com/x.png?a=1//2", "text/plain", strings.NewReader("hello"))
	require.NoError(t, err)
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "app got POST /fetch/https://example.com/x.png?a=1//2 hello", string(got))
}

func TestProxy_proxyHandler(t *testing.T) {
	tests := []struct {
		name   string
		req    func() *http.Request
		assert func(*http.Request)
	}{
		{
			name: "get_request_with_headers",
			req: func() *http.Request {
				req := httptest.NewRequest("GET", fmt.Sprintf("http://localhost:%d", proxyPort), nil)
				req.Header.Set("foo", "bar")
				return req
			},
			assert: func(resp *http.Request) {
				assert.Equal(t, "bar", resp.Header.Get("foo"))
			},
		},
		{
			name: "post_form_request",
			req: func() *http.Request {
				formData := url.Values{}
				formData.Add("foo", "bar")
				req := httptest.NewRequest("POST", fmt.Sprintf("http://localhost:%d", proxyPort), strings.NewReader(formData.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				return req
			},
			assert: func(resp *http.Request) {
				require.NoError(t, resp.ParseForm())
				assert.Equal(t, "bar", resp.Form.Get("foo"))
			},
		},
		{
			name: "get_request_with_query_string",
			req: func() *http.Request {
				return httptest.NewRequest("GET", fmt.Sprintf("http://localhost:%d?q=%s", proxyPort, "air"), nil)
			},
			assert: func(resp *http.Request) {
				q := resp.URL.Query()
				assert.Equal(t, "q=air", q.Encode())
			},
		},
		{
			name: "put_json_request",
			req: func() *http.Request {
				body := []byte(`{"foo": "bar"}`)
				req := httptest.NewRequest("PUT", fmt.Sprintf("http://localhost:%d/a/b/c", proxyPort), bytes.NewBuffer(body))
				req.Header.Set("Content-Type", "application/json; charset=UTF-8")
				return req
			},
			assert: func(resp *http.Request) {
				type Response struct {
					Foo string `json:"foo"`
				}
				var r Response
				require.NoError(t, json.NewDecoder(resp.Body).Decode(&r))
				assert.Equal(t, "/a/b/c", resp.URL.Path)
				assert.Equal(t, "bar", r.Foo)
			},
		},
		{
			name: "post_multipart_request_with_query_string",
			req: func() *http.Request {
				var buf bytes.Buffer
				mw := multipart.NewWriter(&buf)
				require.NoError(t, mw.WriteField("foo", "bar"))
				require.NoError(t, mw.Close())
				req := httptest.NewRequest("POST", fmt.Sprintf("http://localhost:%d?q=%s", proxyPort, "air"), &buf)
				req.Header.Set("Content-Type", mw.FormDataContentType())
				return req
			},
			assert: func(resp *http.Request) {
				require.NoError(t, resp.ParseMultipartForm(1024))
				assert.Equal(t, "bar", resp.MultipartForm.Value["foo"][0])
				assert.Equal(t, "q=air", resp.URL.Query().Encode())
			},
		},
		{
			name: "set_via_header",
			req: func() *http.Request {
				req := httptest.NewRequest("GET", fmt.Sprintf("http://localhost:%d", proxyPort), nil)
				return req
			},
			assert: func(resp *http.Request) {
				assert.Equal(t, fmt.Sprintf("HTTP/1.1 localhost:%d", proxyPort), resp.Header.Get("Via"))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				tt.assert(r)
			}))
			defer srv.Close()
			srvPort := getServerPort(t, srv)
			proxy := NewProxy(&cfgProxy{
				Enabled:   true,
				ProxyPort: proxyPort,
				AppPort:   srvPort,
			})
			proxy.proxyHandler(httptest.NewRecorder(), tt.req())
		})
	}
}

func TestProxy_injectLiveReload(t *testing.T) {
	tests := []struct {
		name   string
		given  *http.Response
		expect string
	}{
		{
			name: "when_no_body_should_not_be_injected",
			given: &http.Response{
				Proto:      "HTTP/1.1",
				ProtoMajor: 1,
				ProtoMinor: 1,
				StatusCode: http.StatusOK,
				Body:       http.NoBody,
			},
			expect: "",
		},
		{
			name: "when_missing_body_should_not_be_injected",
			given: &http.Response{
				Proto:      "HTTP/1.1",
				ProtoMajor: 1,
				ProtoMinor: 1,
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": []string{"text/html"},
				},
				Body: io.NopCloser(strings.NewReader(`<h1>test</h1>`)),
			},
			expect: "<h1>test</h1>",
		},
		{
			name: "when_text_html_and_body_is_present_should_be_injected",
			given: &http.Response{
				Proto:      "HTTP/1.1",
				ProtoMajor: 1,
				ProtoMinor: 1,
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": []string{"text/html"},
				},
				Body: io.NopCloser(strings.NewReader(`<body><h1>test</h1></body>`)),
			},
			expect: fmt.Sprintf(`<body><h1>test</h1><script>%s</script></body>`, ProxyScript),
		},
		{
			name: "when_uppercase_body_tag_should_be_injected",
			given: &http.Response{
				Proto:      "HTTP/1.1",
				ProtoMajor: 1,
				ProtoMinor: 1,
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": []string{"text/html"},
				},
				Body: io.NopCloser(strings.NewReader(`<BODY><h1>test</h1></BODY>`)),
			},
			expect: fmt.Sprintf(`<BODY><h1>test</h1><script>%s</script></BODY>`, ProxyScript),
		},
		{
			name: "when_body_tag_has_whitespace_should_be_injected",
			given: &http.Response{
				Proto:      "HTTP/1.1",
				ProtoMajor: 1,
				ProtoMinor: 1,
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": []string{"text/html"},
				},
				Body: io.NopCloser(strings.NewReader("<body><h1>test</h1></body\n>")),
			},
			expect: fmt.Sprintf("<body><h1>test</h1><script>%s</script></body\n>", ProxyScript),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proxy := NewProxy(&cfgProxy{
				Enabled:   true,
				ProxyPort: 1111,
				AppPort:   2222,
			})
			got, _, _ := proxy.injectLiveReload(tt.given)
			if got != tt.expect {
				// Use a more descriptive error message
				if len(got) > 100 || len(tt.expect) > 100 {
					t.Errorf("Script injection mismatch.\nGot length: %d\nExpected length: %d",
						len(got), len(tt.expect))
				} else {
					t.Errorf("expected page %+v, got %v", tt.expect, got)
				}
			}
		})
	}
}

func TestProxy_reloadHandler(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "thin air")
	}))
	srvPort := getServerPort(t, srv)
	defer srv.Close()

	reloader := &reloader{subCh: make(chan struct{}), reloadCh: make(chan StreamMessage)}
	cfg := &cfgProxy{
		Enabled:   true,
		ProxyPort: proxyPort,
		AppPort:   srvPort,
	}
	proxy := &Proxy{
		config: cfg,
		server: &http.Server{
			Addr: fmt.Sprintf("localhost:%d", proxyPort),
		},
		stream: reloader,
	}

	req := httptest.NewRequest("GET", fmt.Sprintf("http://localhost:%d/internal/reload", proxyPort), nil)
	rec := httptest.NewRecorder()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		proxy.reloadHandler(rec, req)
	}()

	<-reloader.subCh

	reloader.reloadCh <- StreamMessage{
		Type: StreamMessageReload,
		Data: nil,
	}
	close(reloader.reloadCh)
	wg.Wait()

	if !rec.Flushed {
		t.Errorf("request should have been flushed")
	}

	resp := rec.Result()
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Errorf("reading body: %v", err)
	}

	expected := "event: reload\ndata: null\n\n"
	if got := string(bodyBytes); got != expected {
		t.Errorf("expected %q but got %q", expected, got)
	}

	expectedHeaders := map[string]string{
		"Access-Control-Allow-Origin": "*",
		"Content-Type":                "text/event-stream",
		"Cache-Control":               "no-cache",
		"Connection":                  "keep-alive",
	}

	for key, value := range expectedHeaders {
		if got := resp.Header.Get(key); got != value {
			t.Errorf("expected header %s to be %q but got %q", key, value, got)
		}
	}
}

func TestProxy_proxyHandler_AllowOrigin(t *testing.T) {
	const appOrigin = "http://localhost:3000"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/credentials" {
			w.Header().Set("Access-Control-Allow-Origin", appOrigin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
	}))
	defer srv.Close()
	proxy := NewProxy(&cfgProxy{AppPort: getServerPort(t, srv)})

	for path, want := range map[string][]string{
		"/credentials": {appOrigin},
		"/plain":       {"*"},
	} {
		rec := httptest.NewRecorder()
		proxy.proxyHandler(rec, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, want, rec.Header().Values("Access-Control-Allow-Origin"), path)
	}
}

func TestProxy_proxyHandler_GzipHTML(t *testing.T) {
	body := "<body><h1>gzip</h1></body>"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		gzipWriter := gzip.NewWriter(w)
		if _, err := io.WriteString(gzipWriter, body); err != nil {
			t.Errorf("write gzip body: %v", err)
		}
		if err := gzipWriter.Close(); err != nil {
			t.Errorf("close gzip writer: %v", err)
		}
	}))
	defer srv.Close()

	srvPort := getServerPort(t, srv)
	proxy := NewProxy(&cfgProxy{
		Enabled:   true,
		ProxyPort: proxyPort,
		AppPort:   srvPort,
	})

	req := httptest.NewRequest("GET", fmt.Sprintf("http://localhost:%d/", proxyPort), nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	proxy.proxyHandler(rec, req)

	resp := rec.Result()
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, resp.Header.Get("Content-Encoding"))

	responseBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(responseBody), ProxyScript)
}

func TestProxy_proxyHandler_BrotliHTML(t *testing.T) {
	body := "<body><h1>brotli</h1></body>"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Encoding", "br")
		brotliWriter := brotli.NewWriter(w)
		if _, err := io.WriteString(brotliWriter, body); err != nil {
			t.Errorf("write brotli body: %v", err)
		}
		if err := brotliWriter.Close(); err != nil {
			t.Errorf("close brotli writer: %v", err)
		}
	}))
	defer srv.Close()

	srvPort := getServerPort(t, srv)
	proxy := NewProxy(&cfgProxy{
		Enabled:   true,
		ProxyPort: proxyPort,
		AppPort:   srvPort,
	})

	req := httptest.NewRequest("GET", fmt.Sprintf("http://localhost:%d/", proxyPort), nil)
	req.Header.Set("Accept-Encoding", "br")
	rec := httptest.NewRecorder()
	proxy.proxyHandler(rec, req)

	resp := rec.Result()
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, resp.Header.Get("Content-Encoding"))

	responseBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(responseBody), ProxyScript)
}

func TestProxy_proxyHandler_HTMLContentDisposition(t *testing.T) {
	const page = "<html><body>Report</body></html>"
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, err := io.WriteString(gz, page)
	require.NoError(t, err)
	require.NoError(t, gz.Close())

	for _, tt := range []struct {
		name        string
		disposition string
		encoding    string
		body        string
		inject      bool
	}{
		{name: "download", disposition: `attachment; filename="report.html"`, body: page},
		{name: "gzip download", disposition: "Attachment", encoding: "gzip", body: compressed.String()},
		{name: "inline", disposition: `inline; filename="attachment.html"`, body: page, inject: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Content-Disposition", tt.disposition)
				if tt.encoding != "" {
					w.Header().Set("Content-Encoding", tt.encoding)
				}
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()

			proxy := NewProxy(&cfgProxy{AppPort: getServerPort(t, srv)})
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Accept-Encoding", "gzip, br")
			rec := httptest.NewRecorder()
			proxy.proxyHandler(rec, req)

			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, tt.disposition, rec.Header().Get("Content-Disposition"))
			assert.Equal(t, tt.encoding, rec.Header().Get("Content-Encoding"))
			if tt.inject {
				assert.Contains(t, rec.Body.String(), ProxyScript)
				return
			}
			assert.Equal(t, strconv.Itoa(len(tt.body)), rec.Header().Get("Content-Length"))
			require.Equal(t, len(tt.body), rec.Body.Len())
			assert.Equal(t, tt.body, rec.Body.String())
		})
	}
}

// Media types and tag names are case-insensitive. A partial response must stay
// untouched however its content type is written.
func TestProxy_proxyHandler_UppercaseHTML(t *testing.T) {
	const page = "<HTML><BODY>Hello</BODY></HTML>"
	for _, tt := range []struct {
		name   string
		status int
		want   string
	}{
		{name: "full page", status: http.StatusOK, want: "<HTML><BODY>Hello<script>" + ProxyScript + "</script></BODY></HTML>"},
		{name: "partial content", status: http.StatusPartialContent, want: page},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "Text/HTML; charset=utf-8")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, page)
			}))
			defer srv.Close()

			proxy := NewProxy(&cfgProxy{AppPort: getServerPort(t, srv)})
			rec := httptest.NewRecorder()
			proxy.proxyHandler(rec, httptest.NewRequest(http.MethodGet, "/", nil))

			require.Equal(t, tt.status, rec.Code)
			assert.Equal(t, tt.want, rec.Body.String())
			assert.Equal(t, strconv.Itoa(len(tt.want)), rec.Header().Get("Content-Length"))
		})
	}
}

// Only the media type decides whether a response is HTML, not its parameters.
func TestProxy_proxyHandler_HTMLMediaType(t *testing.T) {
	const page = `{"html":"<body>Hello</body>"}`
	for _, tt := range []struct {
		contentType string
		inject      bool
	}{
		{contentType: "text/html", inject: true},
		{contentType: "Text/HTML ; charset=utf-8", inject: true},
		{contentType: "text/html; charset=utf-8; charset=utf-8", inject: true},
		{contentType: `application/json; profile="Text/HTML"`},
		{contentType: `application/json; profile="text/html"`},
		{contentType: `multipart/related; type="Text/HTML"; boundary=x`},
	} {
		t.Run(tt.contentType, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				_, _ = io.WriteString(w, page)
			}))
			defer srv.Close()

			proxy := NewProxy(&cfgProxy{AppPort: getServerPort(t, srv)})
			rec := httptest.NewRecorder()
			proxy.proxyHandler(rec, httptest.NewRequest(http.MethodGet, "/", nil))

			assert.Equal(t, tt.contentType, rec.Header().Get("Content-Type"))
			if tt.inject {
				assert.Contains(t, rec.Body.String(), ProxyScript)
				return
			}
			assert.Equal(t, page, rec.Body.String())
		})
	}
}

func TestLastBodyCloseIndex(t *testing.T) {
	// The script belongs between before and after.
	for _, tt := range []struct {
		name, before, after string
	}{
		{"uppercase tag in trailing comment", "<body>x", "</body><!-- </BODY> -->"},
		{"lowercase tag in trailing comment", "<BODY>x", "</BODY><!-- </body> -->"},
		{"tag in multiline comment", "<body>x", "</body>\n<!--\n</body>\n-->"},
		{"empty comments", "<body><!--><!--->x", "</body><!-- -->"},
		{"unclosed comment", "<body><!-- x", "</body>"},
		{"comment opener in script", `<body><script>s = "<!--"</script>x`, "</body><!-- -->"},
		{"comment opener in attribute", `<body><p title="<!--" id='<!--'>x</p>`, "</body><!-- -->"},
		{"comment opener in textarea", "<body><textarea><!--</textarea>x", "</body><!-- -->"},
		{"tag in trailing script", "<body>x", `</body><script type="a>b">s = "</BODY>"</script >`},
		{"tag in trailing style", "<body>x", "</body><STYLE>/* </body> */</STYLE>"},
		{"tag in attribute", "<body>x", `</body><p title = "</BODY>">`},
		{"stray quote in tag", "<body><p don't>x", "</body><p don't>"},
		{"custom element", "<body><script-x>x", "</body><script></script>"},
		{"self-closing SVG title", "<body><svg><title/></svg>x", "</body>"},
		{"last of several tags", "<body>x</body>y", "</body>"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, len(tt.before), lastBodyCloseIndex(tt.before+tt.after))
		})
	}

	for _, page := range []string{"", "<body>x", "</bodyguard>", "</body", "<body>x<!-- </body> -->"} {
		assert.Equal(t, -1, lastBodyCloseIndex(page), page)
	}
}

// The app picks any coding the request allows, so it must not be offered one
// that the proxy cannot decode. Otherwise the page gets no live reload script.
func TestProxy_proxyHandler_AcceptEncoding(t *testing.T) {
	const page = "<html><body>app</body></html>"
	tests := []struct {
		name   string
		accept []string
		want   []string
	}{
		{name: "browser", accept: []string{"gzip, deflate, br, zstd"}, want: []string{"gzip, br"}},
		{name: "several lines", accept: []string{"zstd, gzip", "br"}, want: []string{"gzip, br"}},
		{name: "weights", accept: []string{"zstd;q=1.0, GZIP; q=0.5, br;q=0, identity;q=0.1"}, want: []string{"GZIP; q=0.5, br;q=0, identity;q=0.1"}},
		{name: "only unsupported", accept: []string{"zstd"}, want: []string{"identity"}},
		{name: "wildcard", accept: []string{"*"}, want: []string{"identity"}},
		// http.Transport adds gzip here and decodes the response itself.
		{name: "no header", want: []string{"gzip"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Values("Accept-Encoding")
				w.Header().Set("Content-Type", "text/html")
				if strings.Contains(strings.Join(got, ","), "zstd") {
					w.Header().Set("Content-Encoding", "zstd")
					_, _ = io.WriteString(w, "compressed")
					return
				}
				_, _ = io.WriteString(w, page)
			}))
			defer srv.Close()

			proxy := NewProxy(&cfgProxy{AppPort: getServerPort(t, srv)})
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			for _, value := range tt.accept {
				req.Header.Add("Accept-Encoding", value)
			}
			rec := httptest.NewRecorder()
			proxy.proxyHandler(rec, req)

			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, tt.want, got)
			assert.Empty(t, rec.Header().Get("Content-Encoding"))
			assert.Contains(t, rec.Body.String(), ProxyScript)
		})
	}
}

func TestProxy_proxyHandler_BodylessHTML(t *testing.T) {
	tests := []struct {
		name          string
		method        string
		status        int
		encoding      string
		contentLength string
	}{
		{name: "HEAD plain", method: http.MethodHead, status: http.StatusOK, contentLength: "42"},
		{name: "HEAD gzip", method: http.MethodHead, status: http.StatusOK, encoding: "gzip", contentLength: "42"},
		{name: "HEAD brotli", method: http.MethodHead, status: http.StatusOK, encoding: "br", contentLength: "42"},
		{name: "204 gzip", method: http.MethodGet, status: http.StatusNoContent, encoding: "gzip"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if tt.encoding != "" {
					w.Header().Set("Content-Encoding", tt.encoding)
				}
				if tt.contentLength != "" {
					w.Header().Set("Content-Length", tt.contentLength)
				}
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()

			srvPort := getServerPort(t, srv)
			proxy := NewProxy(&cfgProxy{
				Enabled:   true,
				ProxyPort: proxyPort,
				AppPort:   srvPort,
			})

			req := httptest.NewRequest(tt.method, fmt.Sprintf("http://localhost:%d/", proxyPort), nil)
			req.Header.Set("Accept-Encoding", "gzip, br")
			rec := httptest.NewRecorder()
			proxy.proxyHandler(rec, req)

			resp := rec.Result()
			defer resp.Body.Close()

			assert.Equal(t, tt.status, resp.StatusCode)
			assert.Equal(t, tt.encoding, resp.Header.Get("Content-Encoding"))
			assert.Equal(t, tt.contentLength, resp.Header.Get("Content-Length"))
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Empty(t, body)
		})
	}
}

func TestDetectContentEncoding(t *testing.T) {
	tests := []struct {
		name     string
		encoding string
		expected contentEncoding
	}{
		{name: "empty", encoding: "", expected: encodingNone},
		{name: "gzip", encoding: "gzip", expected: encodingGzip},
		{name: "x-gzip", encoding: "x-gzip", expected: encodingGzip},
		{name: "gzip_uppercase", encoding: "GZIP", expected: encodingGzip},
		{name: "brotli", encoding: "br", expected: encodingBrotli},
		{name: "brotli_uppercase", encoding: "BR", expected: encodingBrotli},
		{name: "deflate_unsupported", encoding: "deflate", expected: encodingNone},
		{name: "multiple_encodings", encoding: "gzip, br", expected: encodingNone},
		{name: "unknown", encoding: "unknown", expected: encodingNone},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header := http.Header{}
			if tt.encoding != "" {
				header.Set("Content-Encoding", tt.encoding)
			}
			result := detectContentEncoding(header)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestProxy_proxyHandler_SSE(t *testing.T) {
	events := []string{
		"event: message\ndata: {\"id\":1}\n\n",
		"event: message\ndata: {\"id\":2}\n\n",
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("expected flusher")
		}
		w.WriteHeader(http.StatusOK)
		for _, event := range events {
			fmt.Fprint(w, event)
			flusher.Flush()
		}
	}))
	defer srv.Close()

	srvPort := getServerPort(t, srv)
	proxy := NewProxy(&cfgProxy{
		Enabled:   true,
		ProxyPort: proxyPort,
		AppPort:   srvPort,
	})

	req := httptest.NewRequest("GET", fmt.Sprintf("http://localhost:%d/events", proxyPort), nil)
	rec := httptest.NewRecorder()
	proxy.proxyHandler(rec, req)

	resp := rec.Result()
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	expected := strings.Join(events, "")
	assert.Equal(t, expected, string(body))
}

func TestProxy_proxyHandler_StreamOutlivesAppStartTimeout(t *testing.T) {
	const timeout = 500 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: first\n\n")
		w.(http.Flusher).Flush()

		select {
		case <-r.Context().Done():
			return
		case <-time.After(2 * timeout):
			fmt.Fprint(w, "data: second\n\n")
		}
	}))
	defer srv.Close()

	proxy := NewProxy(&cfgProxy{
		AppPort:         getServerPort(t, srv),
		AppStartTimeout: int(timeout.Milliseconds()),
	})
	rec := httptest.NewRecorder()
	proxy.proxyHandler(rec, httptest.NewRequest(http.MethodGet, "/events", nil))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "data: first\n\ndata: second\n\n", rec.Body.String())
}

func TestProxy_proxyHandler_ChunkedStream(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// No Content-Length and an explicit flush make the app send this response chunked.
		w.Header().Set("Content-Type", "application/x-ndjson")
		fmt.Fprint(w, "{\"id\":1}\n")
		w.(http.Flusher).Flush()
		<-release
		fmt.Fprint(w, "{\"id\":2}\n")
	}))
	defer srv.Close()

	proxy := NewProxy(&cfgProxy{
		Enabled:   true,
		ProxyPort: proxyPort,
		AppPort:   getServerPort(t, srv),
	})
	proxySrv := httptest.NewServer(http.HandlerFunc(proxy.proxyHandler))
	defer proxySrv.Close()
	defer close(release)

	firstLine := make(chan string, 1)
	go func() {
		resp, err := http.Get(proxySrv.URL + "/stream")
		if err != nil {
			firstLine <- err.Error()
			return
		}
		defer resp.Body.Close()
		line, _ := bufio.NewReader(resp.Body).ReadString('\n')
		firstLine <- line
	}()

	select {
	case line := <-firstLine:
		assert.Equal(t, "{\"id\":1}\n", line)
	case <-time.After(5 * time.Second):
		t.Fatal("the first chunk was not forwarded before the app finished the response")
	}
}

func TestIsStreamingResponse(t *testing.T) {
	tests := []struct {
		name             string
		headers          http.Header
		transferEncoding []string
		expected         bool
	}{
		{
			name: "SSE content type",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			expected: true,
		},
		{
			name: "SSE with charset",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream; charset=utf-8"},
			},
			expected: true,
		},
		{
			name:             "chunked encoding",
			headers:          http.Header{},
			transferEncoding: []string{"chunked"},
			expected:         true,
		},
		{
			name: "both SSE and chunked",
			headers: http.Header{
				"Content-Type": []string{"text/event-stream"},
			},
			transferEncoding: []string{"chunked"},
			expected:         true,
		},
		{
			name: "regular JSON",
			headers: http.Header{
				"Content-Type": []string{"application/json"},
			},
			expected: false,
		},
		{
			name: "regular HTML",
			headers: http.Header{
				"Content-Type": []string{"text/html"},
			},
			expected: false,
		},
		{
			name:     "no headers",
			headers:  http.Header{},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{
				Header:           tt.headers,
				TransferEncoding: tt.transferEncoding,
			}
			result := isStreamingResponse(resp)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// mockFlusher is a simple mock implementation of http.Flusher for testing
type mockFlusher struct {
	flushed bool
}

func (m *mockFlusher) Flush() {
	m.flushed = true
}

func TestStreamCopy(t *testing.T) {
	t.Run("copies data and flushes", func(t *testing.T) {
		data := []byte("test data for streaming")
		src := bytes.NewReader(data)
		dst := &bytes.Buffer{}
		flusher := &mockFlusher{}

		err := streamCopy(dst, src, flusher)

		require.NoError(t, err)
		assert.Equal(t, data, dst.Bytes())
		assert.True(t, flusher.flushed, "should have called Flush")
	})

	t.Run("handles empty source", func(t *testing.T) {
		src := bytes.NewReader([]byte{})
		dst := &bytes.Buffer{}
		flusher := &mockFlusher{}

		err := streamCopy(dst, src, flusher)

		require.NoError(t, err)
		assert.Empty(t, dst.Bytes())
	})

	t.Run("handles large data", func(t *testing.T) {
		// Create data larger than buffer size (512 bytes)
		data := bytes.Repeat([]byte("x"), 2048)
		src := bytes.NewReader(data)
		dst := &bytes.Buffer{}
		flusher := &mockFlusher{}

		err := streamCopy(dst, src, flusher)

		require.NoError(t, err)
		assert.Equal(t, data, dst.Bytes())
		assert.True(t, flusher.flushed)
	})
}

func TestProxy_proxyHandler_Chunked(t *testing.T) {
	chunks := []string{"chunk1", "chunk2", "chunk3"}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Transfer-Encoding", "chunked")
		w.Header().Set("Content-Type", "application/octet-stream")

		flusher, ok := w.(http.Flusher)
		assert.True(t, ok, "expected flusher")

		w.WriteHeader(http.StatusOK)
		for _, chunk := range chunks {
			fmt.Fprint(w, chunk)
			flusher.Flush()
			time.Sleep(10 * time.Millisecond)
		}
	}))
	defer srv.Close()

	srvPort := getServerPort(t, srv)
	proxy := NewProxy(&cfgProxy{
		Enabled:   true,
		ProxyPort: proxyPort,
		AppPort:   srvPort,
	})

	req := httptest.NewRequest("GET", fmt.Sprintf("http://localhost:%d/stream", proxyPort), nil)
	rec := httptest.NewRecorder()
	proxy.proxyHandler(rec, req)

	resp := rec.Result()
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	// Note: httptest.ResponseRecorder may not preserve Transfer-Encoding header
	// but the actual HTTP response will work correctly
	assert.Empty(t, resp.Header.Get("Content-Length"), "streaming response should not have Content-Length")

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "chunk1chunk2chunk3", string(body))
}

func TestProxy_proxyHandler_NonStreaming(t *testing.T) {
	content := "regular response content"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, content)
	}))
	defer srv.Close()

	srvPort := getServerPort(t, srv)
	proxy := NewProxy(&cfgProxy{
		Enabled:   true,
		ProxyPort: proxyPort,
		AppPort:   srvPort,
	})

	req := httptest.NewRequest("GET", fmt.Sprintf("http://localhost:%d/api", proxyPort), nil)
	rec := httptest.NewRecorder()
	proxy.proxyHandler(rec, req)

	resp := rec.Result()
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	assert.Equal(t, strconv.Itoa(len(content)), resp.Header.Get("Content-Length"))

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, content, string(body))
}

func TestDelHopByHopHeaders(t *testing.T) {
	tests := []struct {
		name   string
		header http.Header
		want   http.Header
	}{
		{
			name: "removes_standard_hop_by_hop_headers",
			header: http.Header{
				"Connection":          {"keep-alive"},
				"Keep-Alive":          {"timeout=5"},
				"Proxy-Authenticate":  {"Basic"},
				"Proxy-Authorization": {"Bearer secret"},
				"Proxy-Connection":    {"keep-alive"},
				"Te":                  {"trailers"},
				"Trailer":             {"Expires"},
				"Transfer-Encoding":   {"chunked"},
				"Upgrade":             {"websocket"},
			},
			want: http.Header{},
		},
		{
			name: "removes_headers_named_by_connection",
			header: http.Header{
				"Connection":   {"keep-alive, X-Custom-Hop"},
				"X-Custom-Hop": {"drop me"},
			},
			want: http.Header{},
		},
		{
			name: "removes_headers_named_across_multiple_connection_values",
			header: http.Header{
				"Connection": {"X-First", "X-Second"},
				"X-First":    {"drop me"},
				"X-Second":   {"drop me too"},
			},
			want: http.Header{},
		},
		{
			name: "keeps_end_to_end_headers",
			header: http.Header{
				"Connection":   {"keep-alive"},
				"Content-Type": {"application/json"},
				"Accept":       {"*/*"},
				"X-Real-Ip":    {"127.0.0.1"},
			},
			want: http.Header{
				"Content-Type": {"application/json"},
				"Accept":       {"*/*"},
				"X-Real-Ip":    {"127.0.0.1"},
			},
		},
		{
			name:   "no_connection_header_is_a_no_op",
			header: http.Header{"Content-Type": {"text/html"}},
			want:   http.Header{"Content-Type": {"text/html"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			delHopByHopHeaders(tt.header)
			assert.Equal(t, tt.want, tt.header)
		})
	}
}

func TestProxy_proxyHandler_StripsHopByHopRequestHeaders(t *testing.T) {
	var upstream http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		upstream = r.Header.Clone()
	}))
	defer srv.Close()

	srvPort := getServerPort(t, srv)
	proxy := NewProxy(&cfgProxy{
		Enabled:   true,
		ProxyPort: proxyPort,
		AppPort:   srvPort,
	})

	req := httptest.NewRequest("GET", fmt.Sprintf("http://localhost:%d", proxyPort), nil)
	req.Header.Set("Connection", "keep-alive, X-Custom-Hop")
	req.Header.Set("X-Custom-Hop", "should not reach the app")
	req.Header.Set("Proxy-Authorization", "Bearer secret")
	req.Header.Set("Keep-Alive", "timeout=5")
	req.Header.Set("X-Real-Header", "should reach the app")
	proxy.proxyHandler(httptest.NewRecorder(), req)

	require.NotNil(t, upstream)
	for _, name := range []string{"X-Custom-Hop", "Proxy-Authorization", "Keep-Alive"} {
		assert.Empty(t, upstream.Get(name), "%s must not be forwarded upstream", name)
	}
	// End-to-end headers must still make it through.
	assert.Equal(t, "should reach the app", upstream.Get("X-Real-Header"))
}

func TestProxy_proxyHandler_XForwardedFor(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		prior      []string
		want       string
	}{
		{name: "ipv4", remoteAddr: "192.0.2.1:1234", want: "192.0.2.1"},
		{name: "ipv6", remoteAddr: "[::1]:1234", want: "::1"},
		{name: "appends_to_prior", remoteAddr: "192.0.2.1:1234", prior: []string{"203.0.113.7"}, want: "203.0.113.7, 192.0.2.1"},
		{name: "appends_to_prior_lines", remoteAddr: "192.0.2.1:1234", prior: []string{"203.0.113.7", "198.51.100.2"}, want: "203.0.113.7, 198.51.100.2, 192.0.2.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = r.Header.Values("X-Forwarded-For")
			}))
			defer srv.Close()

			proxy := NewProxy(&cfgProxy{
				Enabled:   true,
				ProxyPort: proxyPort,
				AppPort:   getServerPort(t, srv),
			})
			req := httptest.NewRequest("GET", fmt.Sprintf("http://localhost:%d", proxyPort), nil)
			req.RemoteAddr = tt.remoteAddr
			for _, v := range tt.prior {
				req.Header.Add("X-Forwarded-For", v)
			}
			proxy.proxyHandler(httptest.NewRecorder(), req)

			assert.Equal(t, []string{tt.want}, got)
		})
	}
}

func TestProxy_proxyHandler_StripsHopByHopResponseHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "X-Custom-Hop")
		w.Header().Set("X-Custom-Hop", "should not reach the client")
		w.Header().Set("Keep-Alive", "timeout=5")
		w.Header().Set("X-Real-Header", "should reach the client")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	srvPort := getServerPort(t, srv)
	proxy := NewProxy(&cfgProxy{
		Enabled:   true,
		ProxyPort: proxyPort,
		AppPort:   srvPort,
	})

	req := httptest.NewRequest("GET", fmt.Sprintf("http://localhost:%d", proxyPort), nil)
	rec := httptest.NewRecorder()
	proxy.proxyHandler(rec, req)

	resp := rec.Result()
	defer resp.Body.Close()
	for _, name := range []string{"X-Custom-Hop", "Keep-Alive"} {
		assert.Empty(t, resp.Header.Get(name), "%s must not be returned to the client", name)
	}
	assert.Equal(t, "should reach the client", resp.Header.Get("X-Real-Header"))
}

func TestProxy_appStartTimeout(t *testing.T) {
	tests := []struct {
		name            string
		appStartDelay   int // milliseconds - simulated app startup delay
		configTimeout   int // milliseconds - configured timeout (0 = use default)
		expectSuccess   bool
		expectInBody    string
		expectNotInBody string
	}{
		{
			name:          "fast_startup_succeeds",
			appStartDelay: 50,
			configTimeout: 1000,
			expectSuccess: true,
			expectInBody:  "OK",
		},
		{
			name:          "slow_startup_within_timeout_succeeds",
			appStartDelay: 500,
			configTimeout: 1000,
			expectSuccess: true,
			expectInBody:  "OK",
		},
		{
			name:            "slow_startup_exceeds_timeout_fails",
			appStartDelay:   1500,
			configTimeout:   500,
			expectSuccess:   false,
			expectInBody:    "unable to reach app",
			expectNotInBody: "OK",
		},
		{
			name:          "uses_default_timeout_when_zero",
			appStartDelay: 500,
			configTimeout: 0, // Should use defaultProxyAppStartTimeout (5000ms)
			expectSuccess: true,
			expectInBody:  "OK",
		},
		{
			name:          "custom_timeout_respected",
			appStartDelay: 800,
			configTimeout: 1000,
			expectSuccess: true,
			expectInBody:  "OK",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Track whether server has "started"
			var serverReady sync.WaitGroup
			serverReady.Add(1)

			// Create a test server that delays before responding
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				// Wait for simulated startup delay on first request
				serverReady.Wait()
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, "OK")
			}))
			defer srv.Close()

			// Simulate app startup delay in background
			go func() {
				if tt.appStartDelay > 0 {
					// Sleep to simulate app initialization time
					time.Sleep(time.Duration(tt.appStartDelay) * time.Millisecond)
				}
				serverReady.Done()
			}()

			srvPort := getServerPort(t, srv)
			proxy := NewProxy(&cfgProxy{
				Enabled:         true,
				ProxyPort:       proxyPort,
				AppPort:         srvPort,
				AppStartTimeout: tt.configTimeout,
			})

			req := httptest.NewRequest("GET", fmt.Sprintf("http://localhost:%d/", proxyPort), nil)
			rec := httptest.NewRecorder()

			proxy.proxyHandler(rec, req)

			resp := rec.Result()
			bodyBytes, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			body := string(bodyBytes)

			if tt.expectSuccess {
				assert.Equal(t, http.StatusOK, resp.StatusCode, "expected successful response")
				assert.Contains(t, body, tt.expectInBody, "response body should contain expected content")
			} else {
				assert.Equal(t, http.StatusInternalServerError, resp.StatusCode, "expected error response")
				assert.Contains(t, body, tt.expectInBody, "error message should contain expected text")
				if tt.expectNotInBody != "" {
					assert.NotContains(t, body, tt.expectNotInBody, "response should not contain unexpected content")
				}
			}
		})
	}
}

func TestProxy_proxyHandler_RetryResendsRequestBody(t *testing.T) {
	tests := []struct {
		name   string
		method string
		body   string
	}{
		{
			name:   "post_with_body",
			method: "POST",
			body:   `{"seconds":60}`,
		},
		{
			name:   "get_without_body",
			method: "GET",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			appPort, closePort := GetPort()
			closePort()

			var (
				mu     sync.Mutex
				bodies []string
			)
			srv := &http.Server{
				Addr: fmt.Sprintf("localhost:%d", appPort),
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					b, _ := io.ReadAll(r.Body)
					mu.Lock()
					bodies = append(bodies, string(b))
					mu.Unlock()
					w.WriteHeader(http.StatusOK)
				}),
			}
			defer srv.Close()

			go func() {
				time.Sleep(300 * time.Millisecond)
				_ = srv.ListenAndServe()
			}()

			proxy := NewProxy(&cfgProxy{
				Enabled:         true,
				ProxyPort:       proxyPort,
				AppPort:         appPort,
				AppStartTimeout: 2000,
			})
			front := httptest.NewServer(http.HandlerFunc(proxy.proxyHandler))
			defer front.Close()

			req, err := http.NewRequest(tt.method, front.URL, strings.NewReader(tt.body))
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, []string{tt.body}, bodies)
		})
	}
}

func TestProxy_proxyHandler_RetryAfterDroppedConnection(t *testing.T) {
	tests := []struct {
		name         string
		method       string
		wantStatus   int
		wantRequests int32
	}{
		{
			name:         "post_is_sent_once",
			method:       http.MethodPost,
			wantStatus:   http.StatusInternalServerError,
			wantRequests: 1,
		},
		{
			name:         "get_is_retried",
			method:       http.MethodGet,
			wantStatus:   http.StatusOK,
			wantRequests: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				// Drop the first two connections after the request was received.
				if requests.Add(1) < 3 {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			proxy := NewProxy(&cfgProxy{
				Enabled:         true,
				ProxyPort:       proxyPort,
				AppPort:         getServerPort(t, srv),
				AppStartTimeout: 2000,
			})

			req := httptest.NewRequest(tt.method, fmt.Sprintf("http://localhost:%d/", proxyPort), strings.NewReader("order"))
			rec := httptest.NewRecorder()
			proxy.proxyHandler(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantRequests, requests.Load())
		})
	}
}

func TestProxyListenFailure(t *testing.T) {
	proxy := NewProxy(&cfgProxy{ProxyPort: 65536})
	exit := &testExiter{t: t, expectCode: 1}
	proxy.run(func(net.Addr) { t.Fatal("reported ready after listen failure") }, exit)
	require.True(t, exit.called)
}

func TestProxyServeFailure(t *testing.T) {
	proxy := NewProxy(&cfgProxy{})
	// Serve refuses an HTTP/2 config without the cipher suite HTTP/2 requires.
	proxy.server.TLSConfig = &tls.Config{
		NextProtos:   []string{"h2"},
		CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384},
	}
	listening := false
	exit := &testExiter{t: t, expectCode: 1}
	proxy.run(func(net.Addr) { listening = true }, exit)
	assert.True(t, listening)
	require.True(t, exit.called)
}

func TestProxyRejectsIncompleteRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("incomplete request reached the app")
	}))
	defer srv.Close()
	proxy := NewProxy(&cfgProxy{AppPort: getServerPort(t, srv)})
	body := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(io.ErrUnexpectedEOF))
	rec := httptest.NewRecorder()
	proxy.proxyHandler(rec, httptest.NewRequest(http.MethodPost, "/", body))

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, rec.Body.String(), "unable to read request body")
}

func TestProxyNegativeStartTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("request reached the app after the startup deadline")
	}))
	defer srv.Close()
	proxy := NewProxy(&cfgProxy{AppPort: getServerPort(t, srv), AppStartTimeout: -1})
	rec := httptest.NewRecorder()
	proxy.proxyHandler(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, rec.Body.String(), "proxy.app_start_timeout")
}

func TestProxyForwardsRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			t.Errorf("proxy followed redirect to %s", r.URL.Path)
			return
		}
		http.Redirect(w, r, "/login", http.StatusFound)
	}))
	defer srv.Close()
	proxy := NewProxy(&cfgProxy{AppPort: getServerPort(t, srv)})
	rec := httptest.NewRecorder()
	proxy.proxyHandler(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	require.Equal(t, http.StatusFound, rec.Code)
	assert.Equal(t, "/login", rec.Header().Get("Location"))
}

func TestProxyInvalidHTMLResponse(t *testing.T) {
	for _, tc := range []struct {
		name, header, value, wantError string
	}{
		{"invalid gzip", "Content-Encoding", "gzip", "failed to init gzip reader"},
		{"truncated body", "Content-Length", "100", "failed to read body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				w.Header().Set(tc.header, tc.value)
				_, _ = io.WriteString(w, "<body>partial</body>")
			}))
			defer srv.Close()
			proxy := NewProxy(&cfgProxy{AppPort: getServerPort(t, srv)})
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			// Explicit negotiation leaves decompression to the proxy.
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()
			proxy.proxyHandler(rec, req)

			require.Equal(t, http.StatusInternalServerError, rec.Code)
			assert.Contains(t, rec.Body.String(), tc.wantError)
			assert.NotContains(t, rec.Body.String(), "partial")
			assert.NotContains(t, rec.Body.String(), ProxyScript)
		})
	}
}

func TestStreamCopyReadError(t *testing.T) {
	src := io.MultiReader(strings.NewReader("data: hello\n\n"), iotest.ErrReader(io.ErrUnexpectedEOF))
	rec := httptest.NewRecorder()
	err := streamCopy(rec, src, rec)

	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Equal(t, "data: hello\n\n", rec.Body.String())
	assert.True(t, rec.Flushed)
}

// Fail the first write but let the recorder capture the handler's diagnostic.
// Headers are already committed by the time a body write fails.
type failedBodyWriter struct {
	http.ResponseWriter
	failed bool
}

func (w *failedBodyWriter) Write(p []byte) (int, error) {
	if !w.failed {
		w.failed = true
		return 0, io.ErrClosedPipe
	}
	return w.ResponseWriter.Write(p)
}

func TestProxyResponseWriteFailure(t *testing.T) {
	for _, tc := range []struct {
		contentType, wantError string
	}{
		{"text/plain", "failed to forward the response body"},
		{"text/html", "unable to inject live reload script"},
	} {
		t.Run(tc.contentType, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, "<body>upstream</body>")
			}))
			defer srv.Close()
			proxy := NewProxy(&cfgProxy{AppPort: getServerPort(t, srv)})
			rec := httptest.NewRecorder()
			w := &failedBodyWriter{ResponseWriter: rec}
			proxy.proxyHandler(w, httptest.NewRequest(http.MethodGet, "/", nil))

			require.True(t, w.failed)
			assert.Contains(t, rec.Body.String(), tc.wantError)
			assert.NotContains(t, rec.Body.String(), "upstream")
		})
	}
}

func TestDetectContentEncodingBlankHeader(t *testing.T) {
	header := http.Header{"Content-Encoding": {""}}
	assert.Equal(t, encodingNone, detectContentEncoding(header))
}

func TestDetectContentEncodingMultipleHeaderValues(t *testing.T) {
	header := http.Header{}
	header.Add("Content-Encoding", "gzip")
	header.Add("Content-Encoding", "br")
	assert.Equal(t, encodingNone, detectContentEncoding(header))
}
