package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DSpeichert/netbootd/metrics"
	"github.com/DSpeichert/netbootd/store"
)

func newProfilesServer(t *testing.T) *Server {
	t.Helper()
	st, err := store.NewStore(store.Config{})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(st, "secret", "/srv")
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func authed(t *testing.T, srv *Server, method, target, body, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Header.Set("Authorization", "secret")
	r.Header.Set("Accept", "application/json")
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	r.RemoteAddr = "192.168.1.10:1234"
	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, r)
	return w
}

const workersYAML = `domain: example.net
pool:
  start: 192.168.1.10/24
  end: 192.168.1.11
mounts:
  - path: /boot.ipxe
    content: profile script
`

func TestProfilesAPI(t *testing.T) {
	srv := newProfilesServer(t)

	if w := authed(t, srv, "PUT", "/api/profiles/workers", workersYAML, ""); w.Code != http.StatusCreated {
		t.Fatalf("PUT profile without ID in body: %d %s", w.Code, w.Body)
	}
	if w := authed(t, srv, "PUT", "/api/profiles/other", "id: workers\n", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("PUT with mismatched ID: %d", w.Code)
	}
	if w := authed(t, srv, "PUT", "/api/profiles/bad", "pool: {start: 10.0.0.5/24, end: 10.0.0.1}\n", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("PUT with a bad pool: %d", w.Code)
	}
	w := authed(t, srv, "GET", "/api/profiles/workers", "", "")
	var p struct{ ID, Domain string }
	if json.Unmarshal(w.Body.Bytes(), &p); w.Code != 200 || p.ID != "workers" || p.Domain != "example.net" {
		t.Fatalf("GET profile: %d %s", w.Code, w.Body)
	}
	// JSON from GET can be PUT back.
	if w2 := authed(t, srv, "PUT", "/api/profiles/workers", w.Body.String(), "application/json"); w2.Code != http.StatusCreated {
		t.Fatalf("PUT JSON round trip: %d %s", w2.Code, w2.Body)
	}
	// JSON with a charset is JSON; JSON sent as YAML is refused, not read as an empty profile.
	if w2 := authed(t, srv, "PUT", "/api/profiles/workers", w.Body.String(), "application/json; charset=utf-8"); w2.Code != http.StatusCreated {
		t.Fatalf("PUT JSON with charset: %d %s", w2.Code, w2.Body)
	}
	if w2 := authed(t, srv, "PUT", "/api/profiles/workers", w.Body.String(), ""); w2.Code != http.StatusBadRequest {
		t.Fatalf("PUT JSON without Content-Type: %d %s", w2.Code, w2.Body)
	}
	if w2 := authed(t, srv, "GET", "/api/profiles/workers", "", ""); !strings.Contains(w2.Body.String(), "example.net") {
		t.Fatalf("profile changed by a refused PUT: %s", w2.Body)
	}
	if w := authed(t, srv, "GET", "/api/profiles", "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"workers"`) {
		t.Fatalf("GET profiles: %d %s", w.Code, w.Body)
	}

	if w := authed(t, srv, "GET", "/api/profiles/workers/next-ip", "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"192.168.1.10/24"`) {
		t.Fatalf("next-ip: %d %s", w.Code, w.Body)
	}
	if w := authed(t, srv, "PUT", "/api/manifests/m1", "id: m1\nipv4: 192.168.1.10/24\nprofile: nope\n", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("manifest naming a missing profile: %d", w.Code)
	}
	if w := authed(t, srv, "PUT", "/api/manifests/m1", "id: m1\nipv4: 192.168.1.10/24\nprofile: workers\n", ""); w.Code != http.StatusCreated {
		t.Fatalf("PUT manifest: %d %s", w.Code, w.Body)
	}
	if w := authed(t, srv, "GET", "/api/profiles/workers/next-ip", "", ""); !strings.Contains(w.Body.String(), `"192.168.1.11/24"`) {
		t.Fatalf("next-ip after use: %d %s", w.Code, w.Body)
	}

	if w := authed(t, srv, "GET", "/api/manifests/m1", "", ""); strings.Contains(w.Body.String(), "example.net") {
		t.Fatalf("plain GET must return the manifest as stored: %s", w.Body)
	}
	if w := authed(t, srv, "GET", "/api/manifests/m1?effective=true", "", ""); !strings.Contains(w.Body.String(), "example.net") {
		t.Fatalf("effective GET: %s", w.Body)
	}
	if w := authed(t, srv, "GET", "/api/self/manifest", "", ""); !strings.Contains(w.Body.String(), "profile script") {
		t.Fatalf("self manifest must be effective: %s", w.Body)
	}

	if w := authed(t, srv, "DELETE", "/api/profiles/workers", "", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "m1") {
		t.Fatalf("DELETE in use: %d %s", w.Code, w.Body)
	}
	authed(t, srv, "DELETE", "/api/manifests/m1", "", "")
	if w := authed(t, srv, "DELETE", "/api/profiles/workers", "", ""); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE: %d %s", w.Code, w.Body)
	}
	if w := authed(t, srv, "GET", "/api/profiles/workers", "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("GET deleted: %d", w.Code)
	}

	r := httptest.NewRequest("GET", "/api/profiles", nil)
	w = httptest.NewRecorder()
	srv.router.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("no authorization: %d", w.Code)
	}
}

func TestBodyTooLarge(t *testing.T) {
	srv := newProfilesServer(t)
	big := "vars:\n  x: " + strings.Repeat("a", maxBodyBytes) + "\n"
	for _, target := range []string{"/api/profiles/p", "/api/manifests/m"} {
		if w := authed(t, srv, "PUT", target, big, ""); w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s: %d", target, w.Code)
		}
	}
}

func TestProfileJSONUnknownKey(t *testing.T) {
	srv := newProfilesServer(t)
	if w := authed(t, srv, "PUT", "/api/profiles/x", `{"BootFilenam": "a"}`, "application/json"); w.Code != http.StatusBadRequest {
		t.Fatalf("misspelt key: %d %s", w.Code, w.Body)
	}
	for _, body := range []string{`{"ID": "x"} trailing`, `{"ID": "x"}{"Domain": "lost"}`} {
		if w := authed(t, srv, "PUT", "/api/profiles/x", body, "application/json"); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	if w := authed(t, srv, "PUT", "/api/profiles/x", "{\"bootfilename\": \"a\"}\n", "application/json"); w.Code != http.StatusCreated {
		t.Fatalf("key in another case: %d %s", w.Code, w.Body)
	}
}

func TestProfileEmptyBody(t *testing.T) {
	srv := newProfilesServer(t)
	if w := authed(t, srv, "PUT", "/api/profiles/w", "domain: x\n", ""); w.Code != http.StatusCreated {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	for _, c := range []struct{ body, ctype string }{{"", ""}, {"  \n", ""}, {"null", ""}, {"~", ""}, {"Null", ""}, {"NULL # x\n", ""}, {"--- Null\n", ""}, {"id: w\n---\ndomain: y\n", ""}, {"null", "application/json"}, {"", "application/json"}} {
		if w := authed(t, srv, "PUT", "/api/profiles/w", c.body, c.ctype); w.Code != http.StatusBadRequest {
			t.Errorf("%q (%s): %d", c.body, c.ctype, w.Code)
		}
	}
	if p := srv.store.FindProfile("w"); p == nil || p.Domain != "x" {
		t.Fatalf("profile changed: %+v", p)
	}
	for _, c := range []struct{ body, ctype string }{{"{}", "application/json"}, {"id: w\n", ""}} {
		if w := authed(t, srv, "PUT", "/api/profiles/w", c.body, c.ctype); w.Code != http.StatusCreated {
			t.Errorf("explicit empty profile %q: %d %s", c.body, w.Code, w.Body)
		}
	}
}

func TestMetricsEndpoint(t *testing.T) {
	srv := newProfilesServer(t)
	if w := authed(t, srv, "GET", "/metrics", "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("without metrics: %d", w.Code)
	}
	srv.Metrics = metrics.New(metrics.Gauges{Profiles: func() int { return len(srv.store.GetAllProfiles()) }})
	if w := authed(t, srv, "GET", "/metrics", "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "netbootd_profiles 0") {
		t.Fatalf("metrics: %d %s", w.Code, w.Body.String()[:200])
	}
	r := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("without authorization: %d", w.Code)
	}
}
