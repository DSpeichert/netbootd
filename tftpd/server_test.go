package tftpd

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DSpeichert/netbootd/config"
	"github.com/DSpeichert/netbootd/manifest"
	"github.com/DSpeichert/netbootd/store"
	"github.com/pin/tftp"
)

// start serves TFTP on loopback with a manifest for 127.0.0.1 whose mounts
// are given as YAML.
func start(t *testing.T, mounts string, opts ...func(*Server)) (*Server, string) {
	t.Helper()
	st, err := store.NewMemoryStore(store.Config{})
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.ManifestFromYaml([]byte("id: lo\nipv4: 127.0.0.1/8\nmac: [02:00:00:00:00:01]\nmounts:\n"+mounts), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutManifest(m); err != nil {
		t.Fatal(err)
	}
	s, _ := NewServer(st, "", config.ServerHints{})
	for _, o := range opts {
		o(s)
	}
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	// Left running: the library's Shutdown reads what Serve set without a
	// lock, which the race detector reports.
	go s.Serve(conn)
	return s, conn.LocalAddr().String()
}

func get(t *testing.T, addr, path string) (string, error) {
	t.Helper()
	c, err := tftp.NewClient(addr)
	if err != nil {
		t.Fatal(err)
	}
	c.SetTimeout(time.Second)
	c.SetRetries(2)
	wt, err := c.Receive(path, "octet")
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	_, err = wt.WriteTo(&buf)
	return buf.String(), err
}

func TestTransfer(t *testing.T) {
	_, addr := start(t, "  - path: /hello\n    content: hi\n")
	got, err := get(t, addr, "/hello")
	if err != nil || got != "hi" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestTransferCap(t *testing.T) {
	s, addr := start(t, "  - path: /hello\n    content: hi\n")
	for i := 0; i < DefaultMaxTransfersPerIP; i++ {
		if !s.acquire("127.0.0.1") {
			t.Fatal("slot refused below the cap")
		}
	}
	_, err := get(t, addr, "/hello")
	if err == nil || !strings.Contains(err.Error(), "server busy") {
		t.Fatalf("over the per-IP cap: err %v, want server busy", err)
	}
	s.release("127.0.0.1")
	if got, err := get(t, addr, "/hello"); err != nil || got != "hi" {
		t.Fatalf("after a slot freed: %q, %v", got, err)
	}
	// The transfer gives its slot back (once its handler returns, just
	// after the client has the last block).
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		s.mu.Lock()
		n := s.transfers["127.0.0.1"]
		s.mu.Unlock()
		if n == DefaultMaxTransfersPerIP-1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slots held: %d, want %d", n, DefaultMaxTransfersPerIP-1)
		}
	}

	// The global cap holds across addresses.
	for i := 0; s.acquire(net.IPv4(10, 0, byte(i/256), byte(i)).String()); i++ {
	}
	s.mu.Lock()
	total := s.total
	s.mu.Unlock()
	if total != DefaultMaxTransfers {
		t.Fatalf("total %d, want %d", total, DefaultMaxTransfers)
	}
}

// An upstream that sends headers and then stalls ends the transfer after the
// idle timeout instead of holding it open.
func TestProxyStalledBody(t *testing.T) {
	stop := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100000")
		w.Write(bytes.Repeat([]byte("x"), 1000))
		w.(http.Flusher).Flush()
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	defer close(stop)
	s, addr := start(t, "  - path: /big\n    proxy: "+up.URL+"/big\n", func(s *Server) { s.proxyIdle = 300 * time.Millisecond })
	if _, err := get(t, addr, "/big"); err == nil {
		t.Fatal("stalled upstream: transfer succeeded")
	}
	// The client gives up either way; the server's handler must end too,
	// and give its slot back, instead of waiting on the upstream forever.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		s.mu.Lock()
		n := s.total
		s.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stalled upstream holds the transfer")
		}
	}
}

func TestProxyClientTimeouts(t *testing.T) {
	s, _ := NewServer(nil, "", config.ServerHints{})
	tr, ok := s.httpClient.Transport.(*http.Transport)
	if !ok || tr.ResponseHeaderTimeout == 0 || tr.TLSHandshakeTimeout == 0 || tr.DialContext == nil {
		t.Fatalf("proxy transport without timeouts: %+v", s.httpClient.Transport)
	}
}

// A client that sends an RRQ and never ACKs gives its slot back after the
// shortened retries (about 3 × 2 s plus backoff), not the library's ~30 s.
func TestUnackedTransferReleased(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the TFTP retries")
	}
	s, addr := start(t, "  - path: /hello\n    content: hi\n")
	c, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write(append([]byte{0, 1}, "/hello\x00octet\x00"...))
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		s.mu.Lock()
		n := s.total
		s.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("RRQ never took a slot")
		}
	}
	begin := time.Now()
	// 3 retries of 2 s plus up to 1 s backoff each: under 12 s. The
	// library's 5 retries take over 12 s even with a 2 s timeout.
	for deadline := begin.Add(12 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		s.mu.Lock()
		n := s.total
		s.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slot still held after %v", time.Since(begin))
		}
	}
}

func TestSetLimits(t *testing.T) {
	s, _ := NewServer(nil, "", config.ServerHints{})
	s.SetLimits(2, 1)
	if !s.acquire("a") || s.acquire("a") || !s.acquire("b") || s.acquire("c") {
		t.Fatal("limits 2 total, 1 per IP not applied")
	}
	s.SetLimits(0, 0) // keeps them
	if s.maxTotal != 2 || s.maxPerIP != 1 {
		t.Fatalf("SetLimits(0, 0) changed them: %d %d", s.maxTotal, s.maxPerIP)
	}
}
