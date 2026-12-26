package httpd

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func getWith(srv *Server, target, remote, authorization string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", target, nil)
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
		target, remote, auth string
		want                 int
	}{
		{"/files/f.txt?spoof=10.0.0.5", "10.0.0.99:1", "", http.StatusForbidden},
		{"/files/f.txt?spoof=10.0.0.5", "10.0.0.99:1", "Bearer wrong", http.StatusForbidden},
		{"/files/f.txt?spoof=not-an-ip", "10.0.0.99:1", "", http.StatusForbidden},
		{"/files/f.txt?spoof=10.0.0.5", "10.0.0.99:1", "Bearer s3cret", http.StatusOK},
		{"/files/f.txt", "10.0.0.5:1", "", http.StatusOK},
	} {
		if w := getWith(srv, tc.target, tc.remote, tc.auth); w.Code != tc.want {
			t.Errorf("GET %s from %s, Authorization %q: %d, want %d", tc.target, tc.remote, tc.auth, w.Code, tc.want)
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
	got := make(chan string, 2)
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
}
