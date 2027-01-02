package runner

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/textproto"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
)

var (
	//go:embed proxy.js
	ProxyScript string

	//go:embed worker.js
	WorkerScript string
)

type Streamer interface {
	AddSubscriber() *Subscriber
	RemoveSubscriber(id int32)
	Reload()
	BuildFailed(msg BuildFailedMsg)
	Stop()
}

// contentEncoding represents the type of content encoding used in HTTP responses.
type contentEncoding int

const (
	encodingNone contentEncoding = iota
	encodingGzip
	encodingBrotli
)

// hopByHopHeaders are connection-specific headers, as defined by RFC 7230
// section 6.1. A proxy must consume them itself rather than forwarding them
// on to the next hop.
var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Proxy-Connection", // non-standard, but widely used
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// delHopByHopHeaders removes the hop-by-hop headers from h, including any
// header named by the Connection header.
func delHopByHopHeaders(h http.Header) {
	// The headers named by Connection must be dropped before Connection itself
	// is removed, otherwise there is nothing left to read the names from.
	for _, f := range h.Values("Connection") {
		for _, sf := range strings.Split(f, ",") {
			if sf = textproto.TrimString(sf); sf != "" {
				h.Del(sf)
			}
		}
	}
	for _, k := range hopByHopHeaders {
		h.Del(k)
	}
}

type Proxy struct {
	server *http.Server
	client *http.Client
	config *cfgProxy
	stream Streamer
}

func NewProxy(cfg *cfgProxy) *Proxy {
	p := &Proxy{
		config: cfg,
		server: &http.Server{
			Addr: net.JoinHostPort(cmp.Or(cfg.Bind, defaultProxyBind), strconv.Itoa(cfg.ProxyPort)),
		},
		client: &http.Client{
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		stream: NewProxyStream(),
	}
	p.server.Handler = p.handler()
	return p
}

func (p *Proxy) Run() {
	p.run(nil, defaultExiter{})
}

func (p *Proxy) run(onListen func(net.Addr), exit exiter) {
	listener, err := net.Listen("tcp", p.server.Addr)
	if err != nil {
		log.Printf("proxy: %v", err)
		exit.Exit(1)
		return
	}
	if onListen != nil {
		onListen(listener.Addr())
	}
	if err := p.server.Serve(listener); err != nil && err != http.ErrServerClosed {
		log.Printf("proxy: %v", err)
		exit.Exit(1)
	}
}

// handler serves air's own endpoints and proxies every other request.
func (p *Proxy) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", p.proxyHandler)
	mux.HandleFunc("/__air_internal/sse", p.reloadHandler)
	mux.HandleFunc("GET /__air_internal/worker.js", p.workerScriptHandler)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/__air_internal/") {
			mux.ServeHTTP(w, r)
			return
		}
		// A ServeMux redirects paths such as "/a//b" to their clean form. Only
		// the app can tell whether it wants that, so skip the mux here.
		p.proxyHandler(w, r)
	})
}

func (p *Proxy) Reload() {
	p.stream.Reload()
}

func (p *Proxy) BuildFailed(msg BuildFailedMsg) {
	p.stream.BuildFailed(msg)
}

func (p *Proxy) injectLiveReload(resp *http.Response) (string, bool, error) {
	var reader io.Reader = resp.Body
	decoded := false

	switch detectContentEncoding(resp.Header) {
	case encodingGzip:
		gzipReader, err := gzip.NewReader(resp.Body)
		if err != nil {
			return "", false, fmt.Errorf("proxy inject: failed to init gzip reader: %w", err)
		}
		defer gzipReader.Close()
		reader = gzipReader
		decoded = true
	case encodingBrotli:
		reader = brotli.NewReader(resp.Body)
		decoded = true
	}

	buf := new(bytes.Buffer)
	if _, err := buf.ReadFrom(reader); err != nil {
		return "", decoded, fmt.Errorf("proxy inject: failed to read body from http response: %w", err)
	}
	page := buf.String()

	// the script will be injected before the end of the body tag. In case the tag is missing, the injection will be skipped with no error.
	body := lastBodyCloseIndex(page)
	if body == -1 {
		return page, decoded, nil
	}

	script := "<script>" + ProxyScript + "</script>"
	return page[:body] + script + page[body:], decoded, nil
}

// htmlToken matches the markup that can hide a closing body tag, and captures
// the closing body tags that are left. Comments, quoted attributes and the text
// of script-like elements are skipped as a whole, because a tag in there is only
// text to the browser. Unclosed ones match nothing and do not hide what follows.
var htmlToken = func() *regexp.Regexp {
	const tagEnd = `(?:=\s*"[^"]*"|=\s*'[^']*'|[^>])*>`
	alternatives := []string{`<!--(?:-?>|.*?--!?>)`, `(</body\s*>)`}
	for _, name := range []string{"script", "style", "textarea", "title"} {
		alternatives = append(alternatives, `<`+name+`(?:>|[\s/]`+tagEnd+`).*?</`+name+`[\s/>]`)
	}
	alternatives = append(alternatives, `</?[a-z]`+tagEnd)
	return regexp.MustCompile(`(?is)` + strings.Join(alternatives, "|"))
}()

// lastBodyCloseIndex returns the index of the last closing body tag in page,
// or -1 if there is none. HTML tag names are case-insensitive and whitespace
// may precede the closing bracket, so "</BODY >" counts as well as "</body>".
func lastBodyCloseIndex(page string) int {
	last := -1
	for _, m := range htmlToken.FindAllStringSubmatchIndex(page, -1) {
		if m[2] >= 0 {
			last = m[2]
		}
	}
	return last
}

func (p *Proxy) proxyHandler(w http.ResponseWriter, r *http.Request) {
	appURL := r.URL
	appURL.Scheme = "http"
	appURL.Host = fmt.Sprintf("localhost:%d", p.config.AppPort)

	// Buffer the body so every retry below can resend it: the client closes
	// the request body after each attempt, even a failed one.
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "proxy handler: unable to read request body", http.StatusInternalServerError)
		return
	}
	req, err := http.NewRequest(r.Method, appURL.String(), bytes.NewReader(bodyBytes))
	if err != nil {
		http.Error(w, "proxy handler: unable to create request", http.StatusInternalServerError)
		return
	}

	// Copy the headers from the original request
	for name, values := range r.Header {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	delHopByHopHeaders(req.Header)
	// X-Forwarded-For lists client IPs, so drop the port and keep any chain
	// from proxies in front of air, the same way httputil.ReverseProxy does.
	clientIP := r.RemoteAddr
	if host, _, err := net.SplitHostPort(clientIP); err == nil {
		clientIP = host
	}
	if prior := req.Header.Values("X-Forwarded-For"); len(prior) > 0 {
		clientIP = strings.Join(prior, ", ") + ", " + clientIP
	}
	req.Header.Set("X-Forwarded-For", clientIP)

	// set the via header
	viaHeaderValue := fmt.Sprintf("%s %s", r.Proto, r.Host)
	req.Header.Set("Via", viaHeaderValue)

	limitAcceptEncoding(req.Header)

	// air will restart the server. it may take a few seconds for it to start back up.
	// therefore, we retry until the server becomes available or this retry loop exits with an error.
	timeout := time.Duration(p.config.AppStartTimeout) * time.Millisecond
	if timeout == 0 {
		timeout = defaultProxyAppStartTimeout * time.Millisecond
	}
	// The request context also controls reads from the response body. Stop the
	// startup timer once headers arrive, but keep client cancellation active.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if timeout < 0 {
		cancel()
	}
	startupTimer := time.AfterFunc(timeout, cancel)

	var resp *http.Response
	resp, err = p.client.Do(req.WithContext(ctx))
	for err != nil {
		// Check if timeout has been exceeded
		if ctx.Err() != nil {
			err = ctx.Err()
			break
		}
		if !canRetry(req.Method, err) {
			startupTimer.Stop()
			http.Error(w, fmt.Sprintf("proxy handler: request to app failed: %v", err), http.StatusInternalServerError)
			return
		}
		time.Sleep(100 * time.Millisecond)
		req.Body, _ = req.GetBody() // cannot fail: the body is a bytes.Reader
		resp, err = p.client.Do(req.WithContext(ctx))
	}
	if err == nil {
		defer resp.Body.Close()
	}
	if !startupTimer.Stop() || err != nil {
		http.Error(w, "proxy handler: unable to reach app (try increasing the proxy.app_start_timeout)", http.StatusInternalServerError)
		return
	}

	// Copy the headers from the proxy response except Content-Length
	for k, vv := range resp.Header {
		for _, v := range vv {
			if k == "Content-Length" {
				continue
			}
			w.Header().Add(k, v)
		}
	}
	// Only the copy in w is filtered: resp.Header is still needed intact below
	// to detect streaming responses.
	delHopByHopHeaders(w.Header())
	// Keep the app's own value: browsers reject "*" for requests with credentials.
	if len(w.Header().Values("Access-Control-Allow-Origin")) == 0 {
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}
	w.Header().Add("Via", viaHeaderValue)

	// Determine if this is a streaming response
	streaming := isStreamingResponse(resp)

	disposition, _, _ := strings.Cut(resp.Header.Get("Content-Disposition"), ";")

	// Bodyless responses have nothing to rewrite. Preserve the original bytes
	// for downloads and for partial responses described by Content-Range.
	skipInjection := r.Method == http.MethodHead ||
		resp.StatusCode == http.StatusNoContent ||
		resp.StatusCode == http.StatusNotModified ||
		resp.StatusCode == http.StatusPartialContent ||
		strings.EqualFold(strings.TrimSpace(disposition), "attachment")

	// Parameters are not part of the media type, and may mention HTML themselves.
	mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")

	if skipInjection || !strings.EqualFold(strings.TrimSpace(mediaType), "text/html") {
		// Check flusher support BEFORE writing headers for streaming responses
		var flusher http.Flusher
		if streaming {
			var ok bool
			flusher, ok = w.(http.Flusher)
			if !ok {
				http.Error(w, "proxy handler: streaming not supported", http.StatusInternalServerError)
				return
			}
		}

		// Set Content-Length only for non-streaming responses
		if !streaming {
			if cl := resp.Header.Get("Content-Length"); cl != "" {
				w.Header().Set("Content-Length", cl)
			}
		}

		w.WriteHeader(resp.StatusCode)

		if streaming {
			// Use streaming copy with immediate flushing
			_ = streamCopy(w, resp.Body, flusher)
			return
		}
		// Use standard copy for non-streaming responses
		if _, err := io.Copy(w, resp.Body); err != nil {
			http.Error(w, "proxy handler: failed to forward the response body", http.StatusInternalServerError)
			return
		}
	} else {
		// HTML: inject live reload script
		page, decoded, err := p.injectLiveReload(resp)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if decoded {
			w.Header().Del("Content-Encoding")
		}
		w.Header().Set("Content-Length", strconv.Itoa((len([]byte(page)))))
		w.WriteHeader(resp.StatusCode)
		if _, err := io.WriteString(w, page); err != nil {
			http.Error(w, "proxy handler: unable to inject live reload script", http.StatusInternalServerError)
			return
		}
	}
}

// canRetry reports whether a failed request can be sent to the app again. After
// a dial error the app never received it. After any other error the app may have
// already processed it, so only methods without side effects are sent again.
func canRetry(method string, err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	default:
		return false
	}
}

// limitAcceptEncoding removes the codings that injectLiveReload cannot decode,
// such as zstd, so the app answers with one that it can.
func limitAcceptEncoding(h http.Header) {
	values := h.Values("Accept-Encoding")
	if len(values) == 0 {
		return
	}
	var kept []string
	for _, item := range strings.Split(strings.Join(values, ","), ",") {
		item = textproto.TrimString(item)
		coding, _, _ := strings.Cut(item, ";")
		switch strings.ToLower(textproto.TrimString(coding)) {
		case "gzip", "x-gzip", "br", "identity":
			kept = append(kept, item)
		}
	}
	// Without the header, http.Transport would ask for gzip on its own.
	h.Set("Accept-Encoding", cmp.Or(strings.Join(kept, ", "), "identity"))
}

// detectContentEncoding determines the content encoding type from HTTP headers.
// Returns encodingNone for unsupported or multiple encodings (e.g., "gzip, br").
func detectContentEncoding(header http.Header) contentEncoding {
	values := header.Values("Content-Encoding")
	if len(values) != 1 {
		return encodingNone
	}
	encoding := values[0]
	if encoding == "" {
		return encodingNone
	}

	// Only support single encoding; multiple encodings (e.g., "gzip, br") are rare
	// and complex to handle, so we skip injection in those cases.
	trimmed := strings.TrimSpace(strings.ToLower(encoding))
	switch trimmed {
	case "gzip", "x-gzip":
		return encodingGzip
	case "br":
		return encodingBrotli
	default:
		return encodingNone
	}
}

func (p *Proxy) reloadHandler(w http.ResponseWriter, r *http.Request) {
	flusher, err := w.(http.Flusher)
	if !err {
		http.Error(w, "reload handler: streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	sub := p.stream.AddSubscriber()
	go func() {
		<-r.Context().Done()
		p.stream.RemoveSubscriber(sub.id)
	}()

	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	for msg := range sub.msgCh {
		fmt.Fprint(w, msg.AsSSE())
		flusher.Flush()
	}
}

func (p *Proxy) workerScriptHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/javascript")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, WorkerScript)
}

func (p *Proxy) Stop() error {
	p.stream.Stop()
	return p.server.Close()
}

// isStreamingResponse determines if the response should be streamed immediately
// without buffering. This applies to:
// 1. Server-Sent Events (SSE): Content-Type contains "text/event-stream"
// 2. Chunked transfer encoding: Transfer-Encoding is "chunked"
func isStreamingResponse(resp *http.Response) bool {
	// Check for SSE
	contentType := resp.Header.Get("Content-Type")
	if strings.Contains(contentType, "text/event-stream") {
		return true
	}

	// Check for chunked encoding. http.Client moves the Transfer-Encoding header
	// out of resp.Header into resp.TransferEncoding.
	return slices.Contains(resp.TransferEncoding, "chunked")
}

// streamCopy copies data from src to dst, flushing after each read.
// This ensures real-time delivery for streaming responses like SSE.
// Uses a 512-byte buffer to balance between latency and performance.
func streamCopy(dst io.Writer, src io.Reader, flusher http.Flusher) error {
	// Use 512-byte buffer for better responsiveness
	buf := make([]byte, 512)

	for {
		nr, readErr := src.Read(buf)
		if nr > 0 {
			nw, writeErr := dst.Write(buf[:nr])
			if writeErr != nil {
				return writeErr
			}
			if nr != nw {
				return io.ErrShortWrite
			}

			// Flush immediately after each write
			flusher.Flush()
		}

		if readErr != nil {
			if readErr == io.EOF {
				return nil
			}
			return readErr
		}
	}
}
