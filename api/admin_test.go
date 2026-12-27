package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/DSpeichert/netbootd/discovery"
	"github.com/DSpeichert/netbootd/events"
)

func TestSuspendByID(t *testing.T) {
	srv := newDiscoveryServer(t)
	if w := authed(t, srv, "PUT", "/api/manifests/m", "id: m\nipv4: 192.168.1.20/24\nmac: [aa:bb:cc:dd:ee:20]\nprofile: workers\n", ""); w.Code != http.StatusCreated {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	if w := authed(t, srv, "POST", "/api/manifests/m/suspend-boot", "", ""); w.Code != http.StatusNoContent || !srv.store.Find("m").Suspended {
		t.Fatalf("suspend: %d %s", w.Code, w.Body)
	}
	// The stored manifest keeps its own fields, not the profile's merged in.
	if m := srv.store.Find("m"); m.Domain != "" || m.Profile != "workers" {
		t.Errorf("stored manifest changed: %+v", m)
	}
	if w := authed(t, srv, "POST", "/api/manifests/m/unsuspend-boot", "", ""); w.Code != http.StatusNoContent || srv.store.Find("m").Suspended {
		t.Fatalf("unsuspend: %d", w.Code)
	}
	list, _ := srv.Events.Get(events.Filter{Manifest: "m"})
	if len(list) != 2 || list[0].Type != events.TypeSuspend || list[1].Type != events.TypeUnsuspend || list[0].Fields["by"] != "api" {
		t.Errorf("events: %+v", list)
	}
	if w := authed(t, srv, "POST", "/api/manifests/nope/suspend-boot", "", ""); w.Code != http.StatusNotFound {
		t.Errorf("unknown manifest: %d", w.Code)
	}
	r := httptest.NewRequest("POST", "/api/manifests/m/suspend-boot", nil)
	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden || srv.store.Find("m").Suspended {
		t.Errorf("without authorization: %d", w.Code)
	}
}

func TestStatus(t *testing.T) {
	srv := newDiscoveryServer(t)
	srv.Version = "v9"
	srv.Config = func() map[string]interface{} {
		return map[string]interface{}{"api": map[string]interface{}{"authorization": "(set)"}}
	}
	authed(t, srv, "PUT", "/api/manifests/m", "id: m\nipv4: 192.168.1.20/24\nmac: [aa:bb:cc:dd:ee:20]\nsuspended: true\n", "")
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:01"})
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:20"}) // has a manifest: not counted
	w := authed(t, srv, "GET", "/api/status", "", "")
	var st Status
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil || w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if st.Version != "v9" || st.Manifests != 1 || st.Suspended != 1 || st.Profiles != 1 || st.Discovered != 1 || st.Config["api"] == nil {
		t.Errorf("%+v", st)
	}
	r := httptest.NewRequest("GET", "/api/status", nil)
	w = httptest.NewRecorder()
	srv.router.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Errorf("without authorization: %d", w.Code)
	}
}

func TestPutManifestIDMustMatchPath(t *testing.T) {
	srv := newDiscoveryServer(t)
	w := authed(t, srv, "PUT", "/api/manifests/other", "id: m1\nipv4: 192.168.1.20/24\nmac: [aa:bb:cc:dd:ee:20]\n", "")
	if w.Code != http.StatusBadRequest || srv.store.Find("m1") != nil || srv.store.Find("other") != nil {
		t.Errorf("mismatched ID: %d %s", w.Code, w.Body)
	}
}
