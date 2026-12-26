package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/DSpeichert/netbootd/discovery"
	"github.com/DSpeichert/netbootd/events"
)

func newDiscoveryServer(t *testing.T) *Server {
	t.Helper()
	srv := newProfilesServer(t)
	srv.Discovered = discovery.New(0)
	srv.Events = events.New(0)
	st := srv.store
	srv.Events.Exists = func(id string) bool { return st.Find(id) != nil }
	if w := authed(t, srv, "PUT", "/api/profiles/workers", workersYAML, ""); w.Code != http.StatusCreated {
		t.Fatalf("PUT profile: %d %s", w.Code, w.Body)
	}
	return srv
}

func TestDiscoveredListAndForget(t *testing.T) {
	srv := newDiscoveryServer(t)
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:01", VendorClass: "PXEClient:Arch:00007"})
	w := authed(t, srv, "GET", "/api/discovered", "", "")
	var list []discovery.Client
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list) != 1 || list[0].MAC != "aa:bb:cc:dd:ee:01" {
		t.Fatalf("GET: %d %s", w.Code, w.Body)
	}
	if w := authed(t, srv, "DELETE", "/api/discovered/AA-BB-CC-DD-EE-01", "", ""); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE: %d", w.Code)
	}
	if len(srv.Discovered.List()) != 0 {
		t.Fatal("not forgotten (MAC in another notation)")
	}
	if w := authed(t, srv, "DELETE", "/api/discovered/nope", "", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("DELETE bad MAC: %d", w.Code)
	}
	// A client that got a manifest another way is not listed.
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:02"})
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:03"})
	authed(t, srv, "PUT", "/api/manifests/x", "id: x\nipv4: 192.168.1.50/24\nmac: [aa:bb:cc:dd:ee:02]\n", "")
	w = authed(t, srv, "GET", "/api/discovered", "", "")
	if strings.Contains(w.Body.String(), "ee:02") || !strings.Contains(w.Body.String(), "ee:03") {
		t.Fatalf("listed: %s", w.Body)
	}
	empty := newProfilesServer(t) // no registry: an empty list, not null
	if w := authed(t, empty, "GET", "/api/discovered", "", ""); strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("without registry: %s", w.Body)
	}
}

func TestAttach(t *testing.T) {
	srv := newDiscoveryServer(t)
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:01", Hostname: "node-a"})

	w := authed(t, srv, "POST", "/api/discovered/aa:bb:cc:dd:ee:01/attach", `{"profile": "workers"}`, "application/json")
	if w.Code != http.StatusCreated {
		t.Fatalf("attach: %d %s", w.Code, w.Body)
	}
	m := srv.store.Find("node-a")
	if m == nil || m.Hostname != "node-a" || m.IPv4.String() != "192.168.1.10/24" || m.Profile != "workers" || len(m.MAC) != 1 {
		t.Fatalf("manifest: %+v", m)
	}
	if len(srv.Discovered.List()) != 0 {
		t.Fatal("attached client still listed as discovered")
	}
	if list, _ := srv.Events.Get(events.Filter{Manifest: "node-a", Types: []string{events.TypeAttach}}); len(list) != 1 ||
		list[0].Fields["ip"] != "192.168.1.10/24" {
		t.Fatalf("attach event: %+v", list)
	}

	for _, c := range []struct {
		name, mac, body string
		code            int
	}{
		{"same MAC again", "aa:bb:cc:dd:ee:01", "profile: workers\nid: other\n", http.StatusConflict},
		{"existing ID", "aa:bb:cc:dd:ee:02", "profile: workers\nid: node-a\n", http.StatusConflict},
		{"taken address", "aa:bb:cc:dd:ee:02", "profile: workers\nipv4: 192.168.1.10\n", http.StatusConflict},
		{"unknown profile", "aa:bb:cc:dd:ee:02", "profile: nope\n", http.StatusBadRequest},
		{"bad ID", "aa:bb:cc:dd:ee:02", "profile: workers\nid: ../x\n", http.StatusBadRequest},
		{"address outside the pool's network without prefix", "aa:bb:cc:dd:ee:02", "profile: workers\nipv4: 10.0.0.5\n", http.StatusBadRequest},
		{"IPv6", "aa:bb:cc:dd:ee:02", "profile: workers\nipv4: 2001:db8::1/64\n", http.StatusBadRequest},
		{"IPv4-mapped, prefix shorter than the IPv4 part", "aa:bb:cc:dd:ee:02", "profile: workers\nipv4: ::ffff:10.0.0.5/90\n", http.StatusBadRequest},
		{"mask /0", "aa:bb:cc:dd:ee:02", "profile: workers\nipv4: 10.0.0.6/0\n", http.StatusBadRequest},
		{"broadcast of the pool's network", "aa:bb:cc:dd:ee:02", "profile: workers\nipv4: 192.168.1.255\n", http.StatusBadRequest},
		{"network of the pool's network", "aa:bb:cc:dd:ee:02", "profile: workers\nipv4: 192.168.1.0\n", http.StatusBadRequest},
		{"multicast", "aa:bb:cc:dd:ee:02", "profile: workers\nipv4: 224.0.0.1/4\n", http.StatusBadRequest},
		{"unknown key", "aa:bb:cc:dd:ee:02", "profile: workers\nipaddr: 10.0.0.5/24\n", http.StatusBadRequest},
		{"bad MAC", "zz", "profile: workers\n", http.StatusBadRequest},
	} {
		if w := authed(t, srv, "POST", "/api/discovered/"+c.mac+"/attach", c.body, ""); w.Code != c.code {
			t.Errorf("%s: got %d %s, want %d", c.name, w.Code, w.Body, c.code)
		}
	}

	// A requested hostname that cannot be an ID: the ID comes from the MAC.
	if w := authed(t, srv, "POST", "/api/discovered/aa:bb:cc:dd:ee:04/attach", `{"profile": "workers", "hostname": "web server", "ipv4": "10.1.0.9/16"}`, "application/json"); w.Code != http.StatusCreated {
		t.Fatalf("hostname not an ID: %d %s", w.Code, w.Body)
	}
	if m := srv.store.Find("mac-aabbccddee04"); m == nil || m.Hostname != "web server" {
		t.Fatalf("manifest: %+v", m)
	}

	// IPv4-mapped with an IPv4 prefix length is the IPv4 address.
	if w := authed(t, srv, "POST", "/api/discovered/aa:bb:cc:dd:ee:05/attach", "profile: workers\nipv4: ::ffff:10.2.0.9/112\n", ""); w.Code != http.StatusCreated {
		t.Fatalf("IPv4-mapped: %d %s", w.Code, w.Body)
	}
	if m := srv.store.Find("mac-aabbccddee05"); m == nil || m.IPv4.String() != "10.2.0.9/16" {
		t.Fatalf("manifest: %+v", m)
	}

	// Explicit address with a prefix outside the pool, default ID from the MAC.
	if w := authed(t, srv, "POST", "/api/discovered/aa:bb:cc:dd:ee:03/attach", "profile: workers\nipv4: 10.0.0.5/16\n", ""); w.Code != http.StatusCreated {
		t.Fatalf("explicit address: %d %s", w.Code, w.Body)
	}
	if m := srv.store.Find("mac-aabbccddee03"); m == nil || m.IPv4.String() != "10.0.0.5/16" || m.Hostname != "mac-aabbccddee03" {
		t.Fatalf("manifest: %+v", m)
	}

	// The pool has one address left: of two concurrent attaches one gets it.
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			mac := []string{"aa:bb:cc:dd:ee:10", "aa:bb:cc:dd:ee:11"}[i]
			codes[i] = authed(t, srv, "POST", "/api/discovered/"+mac+"/attach", "profile: workers\n", "").Code
		}(i)
	}
	wg.Wait()
	if !(codes[0] == 201 && codes[1] == 409 || codes[0] == 409 && codes[1] == 201) {
		t.Fatalf("concurrent attaches: %v", codes)
	}
}

func TestAttachRejects(t *testing.T) {
	srv := newDiscoveryServer(t)
	for _, c := range []struct{ name, path, body, ctype string }{
		{"unknown JSON key", "/api/discovered/52:54:00:00:00:31/attach", `{"profile": "workers", "ip": "10.0.0.99/24"}`, "application/json"},
		{"second JSON object", "/api/discovered/52:54:00:00:00:31/attach", `{"profile": "workers"}{"ipv4": "10.0.0.99/24"}`, "application/json"},
		{"trailing data", "/api/discovered/52:54:00:00:00:31/attach", `{"profile": "workers"} x`, "application/json"},
		{"second YAML document", "/api/discovered/52:54:00:00:00:31/attach", "profile: workers\n---\nipv4: 10.0.0.99/24\n", ""},
		{"8-byte address", "/api/discovered/02:00:5e:10:00:00:00:01/attach", `{"profile": "workers"}`, "application/json"},
	} {
		if w := authed(t, srv, "POST", c.path, c.body, c.ctype); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", c.name, w.Code, w.Body)
		}
	}
	if w := authed(t, srv, "POST", "/api/discovered/52:54:00:00:00:31/attach", strings.Repeat("a", maxBodyBytes+1), ""); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize body: %d", w.Code)
	}
}

func TestAttachLongHostnameFallsBackToMAC(t *testing.T) {
	srv := newDiscoveryServer(t)
	host := strings.Repeat("h", 64)
	w := authed(t, srv, "POST", "/api/discovered/52:54:00:00:00:32/attach", `{"profile": "workers", "hostname": "`+host+`"}`, "application/json")
	if w.Code != http.StatusCreated || srv.store.Find("mac-525400000032") == nil || srv.store.Find("mac-525400000032").Hostname != host {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
