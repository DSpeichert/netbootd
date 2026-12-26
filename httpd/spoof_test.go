package httpd

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func getWith(srv *Server, target, remote, authorization string) *httptest.ResponseRecorder {
	return doWith(srv, "GET", target, remote, authorization)
}

func doWith(srv *Server, method, target, remote, authorization string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	r.RemoteAddr = remote
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey,
		&net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 8080}))
	w := httptest.NewRecorder()
	Handler{server: srv}.ServeHTTP(w, r)
	return w
}

// With the API token set, ?spoof= needs it: otherwise anyone could read what
// is served to any machine. The machine's own requests do not.
func TestSpoofNeedsAuthorization(t *testing.T) {
	srv, _ := newTestServer(t, "http://127.0.0.1:1")
	srv.SetAuthorization("Bearer s3cret")
	for _, tc := range []struct {
		method, target, remote, auth string
		want                         int
	}{
		{"GET", "/files/f.txt?spoof=10.0.0.5", "10.0.0.99:1", "", http.StatusForbidden},
		{"HEAD", "/files/f.txt?spoof=10.0.0.5", "10.0.0.99:1", "", http.StatusForbidden},
		// Only the first spoof value counts, for the check and the lookup
		// alike: an empty one leaves the request the caller's own.
		{"GET", "/files/f.txt?spoof=&spoof=10.0.0.5", "10.0.0.99:1", "", http.StatusNotFound},
		{"GET", "/files/f.txt?spoof=10.0.0.99&spoof=10.0.0.5", "10.0.0.99:1", "", http.StatusForbidden},
		{"GET", "/files/f.txt?spoof=10.0.0.5", "10.0.0.99:1", "Bearer wrong", http.StatusForbidden},
		{"GET", "/files/f.txt?spoof=not-an-ip", "10.0.0.99:1", "", http.StatusForbidden},
		{"GET", "/files/f.txt?spoof=10.0.0.5", "10.0.0.99:1", "Bearer s3cret", http.StatusOK},
		{"GET", "/files/f.txt", "10.0.0.5:1", "", http.StatusOK},
	} {
		if w := doWith(srv, tc.method, tc.target, tc.remote, tc.auth); w.Code != tc.want {
			t.Errorf("%s %s from %s, Authorization %q: %d, want %d", tc.method, tc.target, tc.remote, tc.auth, w.Code, tc.want)
		}
	}
}

// Without a token, ?spoof= stays open, as the API's does.
func TestSpoofOpenWithoutAuthorization(t *testing.T) {
	srv, _ := newTestServer(t, "http://127.0.0.1:1")
	if w := getWith(srv, "/files/f.txt?spoof=10.0.0.5", "10.0.0.99:1", ""); w.Code != http.StatusOK {
		t.Fatalf("spoof without a token set: %d", w.Code)
	}
}

// A proxied spoofed request does not pass the API token on to the upstream;
// the machine's own requests pass their headers on as before.
func TestSpoofTokenNotProxied(t *testing.T) {
	got := make(chan string, 3)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Authorization")
	}))
	defer up.Close()
	srv, _ := newTestServer(t, up.URL+"/")
	srv.SetAuthorization("Bearer s3cret")
	if w := getWith(srv, "/up/x?spoof=10.0.0.5", "10.0.0.99:1", "Bearer s3cret"); w.Code != http.StatusOK {
		t.Fatalf("spoofed proxy request: %d", w.Code)
	}
	if a := <-got; a != "" {
		t.Errorf("upstream got Authorization %q", a)
	}
	if w := getWith(srv, "/up/x", "10.0.0.5:1", "Basic bWU6bWU="); w.Code != http.StatusOK {
		t.Fatalf("own proxy request: %d", w.Code)
	}
	if a := <-got; a != "Basic bWU6bWU=" {
		t.Errorf("machine's own Authorization not passed on: %q", a)
	}
	// The token sent without ?spoof= (or with an empty one) is not passed
	// on either.
	if w := getWith(srv, "/up/x?spoof=", "10.0.0.5:1", "Bearer s3cret"); w.Code != http.StatusOK {
		t.Fatalf("own proxy request with the token: %d", w.Code)
	}
	if a := <-got; a != "" {
		t.Errorf("upstream got the token without spoof: %q", a)
	}
}

// An upgraded (101) spoofed proxy request does not carry the token upstream.
func TestSpoofTokenNotProxiedUpgrade(t *testing.T) {
	got := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Authorization")
		c, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
		rw.Flush()
	}))
	defer up.Close()
	srv, _ := newTestServer(t, up.URL+"/")
	srv.SetAuthorization("Bearer s3cret")
	addr := serveReal(t, srv)
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(c, "GET /up/x?spoof=10.0.0.5 HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer s3cret\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	if a := <-got; a != "" {
		t.Errorf("upstream got Authorization %q", a)
	}
}

// The token is dropped from a proxied request even as a second Authorization
// line, after the machine's own, which still goes.
func TestTokenNotProxiedSecondLine(t *testing.T) {
	got := make(chan []string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Values("Authorization")
	}))
	defer up.Close()
	srv, _ := newTestServer(t, up.URL+"/")
	srv.SetAuthorization("Bearer s3cret")
	r := httptest.NewRequest("GET", "/up/x", nil)
	r.RemoteAddr = "10.0.0.5:1"
	r.Header["Authorization"] = []string{"Basic bWU6bWU=", "Bearer s3cret"}
	r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey,
		&net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 8080}))
	w := httptest.NewRecorder()
	Handler{server: srv}.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("proxy request: %d", w.Code)
	}
	if a := <-got; len(a) != 1 || a[0] != "Basic bWU6bWU=" {
		t.Errorf("upstream got Authorization %q, want only the machine's own", a)
	}
}
