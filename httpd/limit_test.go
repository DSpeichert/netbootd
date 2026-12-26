package httpd

import (
	"bufio"
	"io"
	"net"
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
	srv.writeTimeout = 300 * time.Millisecond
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

// A client that keeps reading is not cut off, however long it takes.
func TestSteadyReaderNotDropped(t *testing.T) {
	srv, _ := newTestServer(t, "http://127.0.0.1:1")
	srv.writeTimeout = 300 * time.Millisecond
	size := 8 << 20
	if err := os.WriteFile(filepath.Join(srv.rootPath, "files", "big.img"), make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	addr := serveReal(t, srv)
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "GET /files/big.img?spoof=10.0.0.5 HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	r := bufio.NewReader(c)
	buf := make([]byte, 1<<20)
	var n int
	start := time.Now()
	for {
		k, err := r.Read(buf)
		n += k
		if err != nil {
			break
		}
		time.Sleep(50 * time.Millisecond) // slow, but steady
	}
	if n < size {
		t.Fatalf("got %d bytes in %v, want at least %d", n, time.Since(start), size)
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
