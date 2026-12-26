package httpd

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DSpeichert/netbootd/config"
	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/manifest"
	"github.com/DSpeichert/netbootd/metrics"
	"github.com/DSpeichert/netbootd/store"
)

func newTestServer(t *testing.T, upstream string) (*Server, *events.Journal) {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "files", "f.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.NewStore(store.Config{})
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.ManifestFromYaml([]byte(`id: m1
ipv4: 10.0.0.5/24
mac: [aa:bb:cc:dd:ee:ff]
mounts:
  - path: /files
    pathIsPrefix: true
    localDir: files
    appendSuffix: true
  - path: /up
    pathIsPrefix: true
    proxy: `+upstream+`
    appendSuffix: true
`), root)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutManifest(m); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(st, root, config.ServerHints{HttpPort: 8080})
	if err != nil {
		t.Fatal(err)
	}
	srv.Events = events.New(0)
	srv.Events.Exists = func(id string) bool { return st.Find(id) != nil }
	return srv, srv.Events
}

func get(srv *Server, target, remote string) *httptest.ResponseRecorder {
	return do(srv, "GET", target, remote)
}

func do(srv *Server, method, target, remote string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	r.RemoteAddr = remote
	r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey,
		&net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 8080}))
	w := httptest.NewRecorder()
	Handler{server: srv}.ServeHTTP(w, r)
	return w
}

func lastEvent(t *testing.T, j *events.Journal) events.Event {
	t.Helper()
	list, _ := j.Get(events.Filter{Manifest: "m1"})
	if len(list) == 0 {
		t.Fatal("no event recorded")
	}
	return list[len(list)-1]
}

func TestRecordsLocalDirTransfer(t *testing.T) {
	srv, j := newTestServer(t, "http://127.0.0.1:1/")
	if w := get(srv, "/files/f.txt", "10.0.0.5:1234"); w.Code != 200 || w.Body.String() != "hello" {
		t.Fatalf("got %d %q", w.Code, w.Body.String())
	}
	e := lastEvent(t, j)
	if e.Type != events.TypeHTTP || e.Message != "/files/f.txt" || e.Fields["status"] != "200" ||
		e.Fields["sent"] != "5" || e.Fields["kind"] != "localDir" || e.Fields["error"] != "" {
		t.Errorf("got %+v", e)
	}

	get(srv, "/files/missing", "10.0.0.5:1234")
	if e := lastEvent(t, j); e.Fields["status"] != "404" || e.Fields["error"] == "" {
		t.Errorf("missing file: %+v", e)
	}
}

func TestRecordsProxyFailureWithError(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close() // connection refused from now on

	srv, j := newTestServer(t, url+"/")
	if w := get(srv, "/up/x", "10.0.0.5:1234"); w.Code != http.StatusBadGateway {
		t.Fatalf("got %d", w.Code)
	}
	if e := lastEvent(t, j); e.Fields["status"] != "502" || e.Fields["kind"] != "proxy" || e.Fields["error"] == "" {
		t.Errorf("got %+v", e)
	}
}

func TestRecordsProxyStatusNot1xx(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</style.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("body"))
	}))
	defer up.Close()

	srv, j := newTestServer(t, up.URL+"/")
	// A real server: httptest.ResponseRecorder would take the 103 as final.
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = "10.0.0.5:1234" // the manifest's machine
		Handler{server: srv}.ServeHTTP(w, r)
	}))
	defer front.Close()
	resp, err := http.Get(front.URL + "/up/x")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "body" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	if e := lastEvent(t, j); e.Fields["status"] != "200" || e.Fields["sent"] != "4" {
		t.Errorf("got %+v", e)
	}
}

func TestSpoofedRequestNotRecorded(t *testing.T) {
	srv, j := newTestServer(t, "http://127.0.0.1:1/")
	if w := get(srv, "/files/f.txt?spoof=10.0.0.5", "10.0.0.99:1234"); w.Code != 200 {
		t.Fatalf("got %d", w.Code)
	}
	if list, _ := j.Get(events.Filter{Manifest: "m1"}); len(list) != 0 {
		t.Errorf("spoofed request recorded: %+v", list)
	}
}

func TestMetricsCounted(t *testing.T) {
	srv, _ := newTestServer(t, "http://127.0.0.1:1/")
	srv.Metrics = metrics.New(metrics.Gauges{})
	get(srv, "/files/f.txt", "10.0.0.5:1234")
	get(srv, "/files/f.txt?spoof=10.0.0.5", "10.0.0.99:1234") // spoofed: no event, but counted
	get(srv, "/files/missing", "10.0.0.5:1234")
	get(srv, "/x", "10.0.0.77:1234") // no manifest
	w := httptest.NewRecorder()
	srv.Metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{
		`netbootd_http_responses_total{code="200"} 2`,
		`netbootd_http_responses_total{code="404"} 2`,
		`netbootd_transfers_total{kind="localDir",protocol="http",result="ok"} 2`,
		`netbootd_transfers_total{kind="none",protocol="http",result="error"} 2`,
		`netbootd_transfer_bytes_total{kind="localDir",protocol="http"} 10`,
	} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("missing %q in\n%s", want, w.Body)
		}
	}
}

func TestHead(t *testing.T) {
	srv, j := newTestServer(t, "http://127.0.0.1:1/")
	w := do(srv, "HEAD", "/files/f.txt", "10.0.0.5:1234")
	if w.Code != 200 || w.Header().Get("Content-Length") != "5" || w.Body.Len() != 0 {
		t.Fatalf("HEAD: %d %v %q", w.Code, w.Header(), w.Body)
	}
	if e := lastEvent(t, j); e.Fields["method"] != "HEAD" || e.Fields["sent"] != "0" {
		t.Errorf("event: %+v", e)
	}
	if e := (do(srv, "GET", "/files/f.txt", "10.0.0.5:1234")); e.Code != 200 || lastEvent(t, j).Fields["method"] != "" {
		t.Errorf("GET event has a method: %+v", lastEvent(t, j))
	}
	if w := do(srv, "POST", "/files/f.txt", "10.0.0.5:1234"); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET, HEAD" {
		t.Errorf("POST: %d %v", w.Code, w.Header())
	}
}
