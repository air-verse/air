package runner

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startWebSocketApp starts an app that accepts every upgrade and passes the raw connection to serve.
func startWebSocketApp(t *testing.T, serve func(r *http.Request, conn net.Conn, buf *bufio.ReadWriter)) *httptest.Server {
	t.Helper()
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Connection") != "Upgrade" || r.Header.Get("Upgrade") != "websocket" {
			http.Error(w, "not a websocket handshake", http.StatusBadRequest)
			return
		}
		conn, buf, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n"+
			"Sec-WebSocket-Accept: accept-%s\r\nSet-Cookie: a=1\r\nSet-Cookie: b=2\r\n\r\n", r.Header.Get("Sec-WebSocket-Key"))
		serve(r, conn, buf)
	}))
	t.Cleanup(app.Close)
	return app
}

// dialWebSocketProxy starts a proxy for the app and sends it a handshake followed by early in the same write.
func dialWebSocketProxy(t *testing.T, appPort int, early string) (net.Conn, *bufio.Reader, string) {
	t.Helper()
	proxy := NewProxy(&cfgProxy{Enabled: true, AppPort: appPort, AppStartTimeout: 5000})
	front := httptest.NewServer(http.HandlerFunc(proxy.proxyHandler))
	t.Cleanup(front.Close)

	host := front.Listener.Addr().String()
	conn, err := net.Dial("tcp", host)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))

	_, err = fmt.Fprintf(conn, "GET /ws?room=1 HTTP/1.1\r\nHost: %s\r\nOrigin: http://%s\r\n"+
		"Connection: keep-alive, Upgrade\r\nUpgrade: WebSocket\r\nSec-WebSocket-Key: key\r\n\r\n%s", host, host, early)
	require.NoError(t, err)
	return conn, bufio.NewReader(conn), host
}

func TestProxy_proxyHandler_WebSocketTunnel(t *testing.T) {
	appRequest := make(chan *http.Request, 1)
	app := startWebSocketApp(t, func(r *http.Request, conn net.Conn, buf *bufio.ReadWriter) {
		appRequest <- r
		_, _ = io.Copy(conn, buf)
	})
	conn, reader, host := dialWebSocketProxy(t, getServerPort(t, app), "early")

	resp, err := http.ReadResponse(reader, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	assert.Equal(t, "Upgrade", resp.Header.Get("Connection"))
	assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))
	assert.Equal(t, "accept-key", resp.Header.Get("Sec-WebSocket-Accept"))
	assert.Equal(t, []string{"a=1", "b=2"}, resp.Header.Values("Set-Cookie"))

	r := <-appRequest
	assert.Equal(t, "/ws?room=1", r.RequestURI)
	assert.Equal(t, host, r.Host)
	assert.Equal(t, "http://"+host, r.Header.Get("Origin"))

	got := make([]byte, len("early"))
	_, err = io.ReadFull(reader, got)
	require.NoError(t, err)
	assert.Equal(t, "early", string(got))

	// Not valid UTF-8 or HTML: the tunnel must not interpret frames.
	frame := "\x82\x04\x00\xff</body>"
	_, err = io.WriteString(conn, frame)
	require.NoError(t, err)
	got = make([]byte, len(frame))
	_, err = io.ReadFull(reader, got)
	require.NoError(t, err)
	assert.Equal(t, frame, string(got))
}

func TestProxy_proxyHandler_WebSocketClosedByApp(t *testing.T) {
	app := startWebSocketApp(t, func(_ *http.Request, conn net.Conn, _ *bufio.ReadWriter) {
		_, _ = io.WriteString(conn, "bye")
	})
	_, reader, _ := dialWebSocketProxy(t, getServerPort(t, app), "")

	resp, err := http.ReadResponse(reader, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	rest, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, "bye", string(rest))
}

func TestProxy_proxyHandler_WebSocketClosedByClient(t *testing.T) {
	appDone := make(chan struct{})
	app := startWebSocketApp(t, func(_ *http.Request, _ net.Conn, buf *bufio.ReadWriter) {
		_, _ = io.Copy(io.Discard, buf)
		close(appDone)
	})
	conn, reader, _ := dialWebSocketProxy(t, getServerPort(t, app), "")

	resp, err := http.ReadResponse(reader, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	require.NoError(t, conn.Close())
	select {
	case <-appDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the app connection stayed open after the client left")
	}
}

func TestProxy_proxyHandler_WebSocketReplyAfterClientFinishedSending(t *testing.T) {
	app := startWebSocketApp(t, func(_ *http.Request, conn net.Conn, buf *bufio.ReadWriter) {
		got, _ := io.ReadAll(buf)
		fmt.Fprintf(conn, "reply to %s", got)
	})
	conn, reader, _ := dialWebSocketProxy(t, getServerPort(t, app), "bye")

	resp, err := http.ReadResponse(reader, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	require.NoError(t, conn.(*net.TCPConn).CloseWrite())
	rest, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, "reply to bye", string(rest))
}

func TestProxy_proxyHandler_WebSocketRejectedByApp(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad origin", http.StatusForbidden)
	}))
	defer app.Close()
	_, reader, _ := dialWebSocketProxy(t, getServerPort(t, app), "")

	resp, err := http.ReadResponse(reader, nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "bad origin\n", string(body))
}

// hijackableRecorder is a response recorder whose connection can be taken over.
type hijackableRecorder struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (r *hijackableRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return r.conn, bufio.NewReadWriter(bufio.NewReader(r.conn), bufio.NewWriter(r.conn)), nil
}

func TestTunnelWebSocket_AppConnectionNotWritable(t *testing.T) {
	w := httptest.NewRecorder()
	tunnelWebSocket(w, &http.Response{StatusCode: http.StatusSwitchingProtocols, Body: http.NoBody})
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, w.Body.String(), "app connection is not writable")
}

func TestTunnelWebSocket_ClientConnectionNotHijackable(t *testing.T) {
	app, appPeer := net.Pipe()
	defer app.Close()
	defer appPeer.Close()

	w := httptest.NewRecorder()
	tunnelWebSocket(w, &http.Response{StatusCode: http.StatusSwitchingProtocols, Body: app})
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, w.Body.String(), "unable to take over the connection")
}

func TestTunnelWebSocket_ClientGoneBeforeHandshake(t *testing.T) {
	app, appPeer := net.Pipe()
	defer app.Close()
	defer appPeer.Close()
	client, clientPeer := net.Pipe()
	defer client.Close()
	require.NoError(t, clientPeer.Close())

	done := make(chan struct{})
	go func() {
		defer close(done)
		w := &hijackableRecorder{ResponseRecorder: httptest.NewRecorder(), conn: client}
		tunnelWebSocket(w, &http.Response{StatusCode: http.StatusSwitchingProtocols, Body: app})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the tunnel kept waiting for the app after the client left")
	}
}

func TestIsWebSocketUpgrade(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		connection []string
		upgrade    string
		want       bool
	}{
		{name: "browser", method: http.MethodGet, connection: []string{"Upgrade"}, upgrade: "websocket", want: true},
		{name: "token_list_and_case", method: http.MethodGet, connection: []string{"keep-alive, upgrade"}, upgrade: "WebSocket", want: true},
		{name: "separate_connection_lines", method: http.MethodGet, connection: []string{"keep-alive", "Upgrade"}, upgrade: "websocket", want: true},
		{name: "h2c", method: http.MethodGet, connection: []string{"Upgrade, HTTP2-Settings"}, upgrade: "h2c"},
		{name: "upgrade_not_in_connection", method: http.MethodGet, connection: []string{"keep-alive"}, upgrade: "websocket"},
		{name: "similar_connection_token", method: http.MethodGet, connection: []string{"x-upgrade"}, upgrade: "websocket"},
		{name: "post", method: http.MethodPost, connection: []string{"Upgrade"}, upgrade: "websocket"},
		{name: "plain_request", method: http.MethodGet},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, "/", nil)
			r.Header["Connection"] = tt.connection
			r.Header.Set("Upgrade", tt.upgrade)
			assert.Equal(t, tt.want, isWebSocketUpgrade(r))
		})
	}
}
