package httpd

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// serveReal runs srv on a loopback listener; the manifest is for 10.0.0.5, so
// requests spoof it.
func serveReal(t *testing.T, srv *Server) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	t.Cleanup(func() { srv.httpServer.Close() })
	return l.Addr().String()
}

func openConns(srv *Server) int {
	srv.limits.mu.Lock()
	defer srv.limits.mu.Unlock()
	return srv.limits.open
}

func waitConns(t *testing.T, srv *Server, want int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		n := openConns(srv)
		if n == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("open connections %d, want %d", n, want)
		}
	}
}

// A client that requests a large file and never reads is dropped after the
// write timeout, and its connection (and the open file) released.
func TestSlowReaderDropped(t *testing.T) {
	srv, _ := newTestServer(t, "http://127.0.0.1:1")
	srv.setWriteTimeout(300 * time.Millisecond)
	big := make([]byte, 64<<20)
	if err := os.WriteFile(filepath.Join(srv.rootPath, "files", "big.img"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	addr := serveReal(t, srv)
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.(*net.TCPConn).SetReadBuffer(4096)
	io.WriteString(c, "GET /files/big.img?spoof=10.0.0.5 HTTP/1.1\r\nHost: x\r\n\r\n")
	waitConns(t, srv, 1)
	// Never read: the server must give up on its own.
	waitConns(t, srv, 0)
}

// A client that keeps reading is not cut off, however long it takes: with
// its small receive buffer and a file far larger than the socket buffers,
// the server's writes block on it throughout, for several times the write
// timeout in all. The client reads at a set rate by the clock (catching up
// after any stall of its own), fast enough that no one write of the server's
// (32 KiB) waits near the timeout, even on a slow, loaded machine.
func TestSteadyReaderNotDropped(t *testing.T) {
	srv, _ := newTestServer(t, "http://127.0.0.1:1")
	srv.setWriteTimeout(1500 * time.Millisecond)
	const (
		size     = 64 << 20
		rate     = 512 << 10 // bytes per second: a 32 KiB write waits ~60 ms
		duration = 4 * 1500 * time.Millisecond
	)
	if err := os.WriteFile(filepath.Join(srv.rootPath, "files", "big.img"), make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	addr := serveReal(t, srv)
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.(*net.TCPConn).SetReadBuffer(4096)
	io.WriteString(c, "GET /files/big.img?spoof=10.0.0.5 HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	buf := make([]byte, 4<<10)
	var n int
	start := time.Now()
	for time.Since(start) < duration {
		k, err := c.Read(buf)
		n += k
		if err != nil {
			t.Fatalf("dropped after %d bytes in %v: %v", n, time.Since(start), err)
		}
		if ahead := time.Duration(float64(n)/rate*float64(time.Second)) - time.Since(start); ahead > 0 {
			time.Sleep(ahead)
		}
	}
	if n >= size {
		t.Fatalf("whole file read in %v: the server's writes never blocked", time.Since(start))
	}
}

func TestConnectionCapPerIP(t *testing.T) {
	srv, _ := newTestServer(t, "http://127.0.0.1:1")
	srv.limits.perIP = 2
	addr := serveReal(t, srv)
	var conns []net.Conn
	for i := 0; i < 2; i++ {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		conns = append(conns, c)
	}
	waitConns(t, srv, 2)
	extra, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer extra.Close()
	extra.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := extra.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("connection over the cap: %v, want EOF", err)
	}
	conns[0].Close()
	waitConns(t, srv, 1)
}

// A response without a body, sent after an upstream took longer than the
// write timeout, still reaches the client.
func TestBodylessAfterSlowUpstream(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(600 * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer up.Close()
	srv, _ := newTestServer(t, up.URL+"/")
	srv.setWriteTimeout(300 * time.Millisecond)
	addr := serveReal(t, srv)
	resp, err := http.Get("http://" + addr + "/up/x?spoof=10.0.0.5")
	if err != nil {
		t.Fatalf("lost the 204: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status %d, want 204", resp.StatusCode)
	}
}

type failingReader struct{ n int }

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, errors.New("read failed")
	}
	k := min(f.n, len(p))
	f.n -= k
	return k, nil
}

// A source that fails mid-body is recorded as a failed transfer.
func TestReadFromKeepsSourceError(t *testing.T) {
	rec := &statusRecorder{ResponseWriter: httptest.NewRecorder()}
	n, err := rec.ReadFrom(&failingReader{n: 100})
	if err == nil || rec.err == nil || n != 100 || rec.written != 100 {
		t.Fatalf("n %d err %v rec.err %v written %d", n, err, rec.err, rec.written)
	}
}

// A chunked body whose end comes after a pause longer than the write timeout
// still arrives whole: the end is written after the handler returns.
func TestChunkedEndAfterPause(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello")
		w.(http.Flusher).Flush()
		time.Sleep(600 * time.Millisecond)
	}))
	defer up.Close()
	srv, _ := newTestServer(t, up.URL+"/")
	srv.setWriteTimeout(300 * time.Millisecond)
	srv.proxyIdle = 5 * time.Second
	addr := serveReal(t, srv)
	resp, err := http.Get("http://" + addr + "/up/x?spoof=10.0.0.5")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || string(b) != "hello" {
		t.Fatalf("body %q, err %v", b, err)
	}
}

// An upstream that stops sending mid-body ends the request (and frees the
// connection) instead of holding it as long as the client waits.
func TestProxyStalledBody(t *testing.T) {
	stop := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100000")
		io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	defer close(stop)
	srv, _ := newTestServer(t, up.URL+"/")
	srv.proxyIdle = 300 * time.Millisecond
	addr := serveReal(t, srv)
	c := &http.Client{Timeout: 10 * time.Second}
	begin := time.Now()
	// Headers and the partial body may still be in the server's buffer when
	// the request ends: either the GET or reading its body fails.
	resp, err := c.Get("http://" + addr + "/up/x?spoof=10.0.0.5")
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("stalled upstream: response read without error")
	}
	if d := time.Since(begin); d > 5*time.Second {
		t.Fatalf("stalled upstream held the request for %v (%v)", d, err)
	}
}

func TestProxyTransportTimeouts(t *testing.T) {
	srv, _ := newTestServer(t, "http://127.0.0.1:1/")
	tr, ok := srv.proxyTransport.(*http.Transport)
	if !ok || tr.ResponseHeaderTimeout == 0 || tr.TLSHandshakeTimeout == 0 || tr.DialContext == nil {
		t.Fatalf("proxy transport without timeouts: %+v", srv.proxyTransport)
	}
}

// A connection upgrade (101) still passes through a proxy mount.
func TestProxyUpgrade(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "test" {
			http.Error(w, "no upgrade", http.StatusBadRequest)
			return
		}
		c, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
		rw.Flush()
		line, _ := rw.ReadString('\n')
		rw.WriteString("echo " + line)
		rw.Flush()
	}))
	defer up.Close()
	srv, _ := newTestServer(t, up.URL+"/")
	addr := serveReal(t, srv)
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(c, "GET /up/x?spoof=10.0.0.5 HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
	r := bufio.NewReader(c)
	resp, err := http.ReadResponse(r, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	io.WriteString(c, "hi\n")
	if line, err := r.ReadString('\n'); err != nil || line != "echo hi\n" {
		t.Fatalf("after upgrade: %q %v", line, err)
	}
}

// A 103 relayed from an upstream that took longer than the write timeout
// still reaches the client, and so does the response after it.
func TestEarlyHintsAfterSlowUpstream(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(600 * time.Millisecond)
		w.Header().Set("Link", "</x>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		io.WriteString(w, "body")
	}))
	defer up.Close()
	srv, _ := newTestServer(t, up.URL+"/")
	srv.setWriteTimeout(300 * time.Millisecond)
	addr := serveReal(t, srv)
	resp, err := http.Get("http://" + addr + "/up/x?spoof=10.0.0.5")
	if err != nil {
		t.Fatalf("lost the response after a 103: %v", err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); resp.StatusCode != 200 || string(b) != "body" {
		t.Fatalf("got %d %q", resp.StatusCode, b)
	}
}

// Pipelined requests for errors (no mount resolved, so no recorder), never
// read: the server's writes block once the buffers fill, and the write
// deadline must still drop the connection.
func TestPipelinedErrorsNeverRead(t *testing.T) {
	srv, _ := newTestServer(t, "http://127.0.0.1:1")
	srv.setWriteTimeout(300 * time.Millisecond)
	addr := serveReal(t, srv)
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.(*net.TCPConn).SetReadBuffer(4096)
	req := []byte("GET /nothing-here-at-all HTTP/1.1\r\nHost: x\r\n\r\n")
	batch := make([]byte, 0, len(req)*1000)
	for i := 0; i < 1000; i++ {
		batch = append(batch, req...)
	}
	waitConns(t, srv, 1)
	for i := 0; i < 400; i++ {
		c.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
		if _, err := c.Write(batch); err != nil {
			break // the server stopped reading, or dropped us
		}
	}
	waitConns(t, srv, 0)
}

// net/http writes its own replies to requests it cannot parse (400, 431)
// without calling the handler: http.Server.WriteTimeout is their only write
// deadline. (Pipelined 404s that just fill the buffers, then a malformed
// request, never read, held a connection forever without it. Reproducing
// that takes a sweep over the number of 404s, too slow and load-sensitive
// for a unit test; this checks the setting.)
func TestServerWriteTimeoutSet(t *testing.T) {
	srv, _ := newTestServer(t, "http://127.0.0.1:1")
	if srv.httpServer.WriteTimeout != writeTimeout {
		t.Fatalf("http.Server.WriteTimeout %v, want %v", srv.httpServer.WriteTimeout, writeTimeout)
	}
}
