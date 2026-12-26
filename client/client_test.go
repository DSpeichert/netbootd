package client

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/DSpeichert/netbootd/api"
	"github.com/DSpeichert/netbootd/discovery"
	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/store"
)

const workers = `id: workers
pool:
  start: 10.0.0.100/24
  end: 10.0.0.110
bootFilename: boot.ipxe
`

// serve runs a real API server on a loopback port and returns a client for it.
func serve(t *testing.T) (*Client, *api.Server) {
	t.Helper()
	st, err := store.NewStore(store.Config{})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := api.NewServer(st, "Bearer t", "/srv")
	if err != nil {
		t.Fatal(err)
	}
	srv.Events = events.New(0)
	srv.Events.Exists = func(id string) bool { return st.Find(id) != nil }
	srv.Discovered = discovery.New(0)
	srv.Version = "test"
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	t.Cleanup(func() { l.Close() })
	c, err := New("http://"+l.Addr().String(), "Bearer t", "")
	if err != nil {
		t.Fatal(err)
	}
	return c, srv
}

func TestClient(t *testing.T) {
	c, srv := serve(t)
	ctx := context.Background()
	if _, _, err := c.Do(ctx, "PUT", "/api/profiles/workers", "json", []byte(workers), "text/yaml"); err != nil {
		t.Fatal(err)
	}
	srv.Discovered.Seen(discovery.Client{MAC: "aa:bb:cc:dd:ee:01", Hostname: "node1", VendorClass: "PXEClient"})

	if ip, err := c.NextIP(ctx, "workers"); err != nil || ip != "10.0.0.100/24" {
		t.Fatalf("NextIP: %q %v", ip, err)
	}
	list, err := c.Discovered(ctx)
	if err != nil || len(list) != 1 || list[0].Hostname != "node1" {
		t.Fatalf("Discovered: %+v %v", list, err)
	}
	m, err := c.Attach(ctx, "aa:bb:cc:dd:ee:01", api.AttachRequest{Profile: "workers"})
	if err != nil || m.ID != "node1" || m.IPv4.String() != "10.0.0.100/24" {
		t.Fatalf("Attach: %+v %v", m, err)
	}
	if list, err := c.Discovered(ctx); err != nil || len(list) != 0 {
		t.Errorf("attached client still listed: %+v %v", list, err)
	}
	all, err := c.Manifests(ctx)
	if err != nil || all["node1"].Profile != "workers" {
		t.Fatalf("Manifests: %+v %v", all, err)
	}
	if eff, err := c.Manifest(ctx, "node1", true); err != nil || eff.BootFilename != "boot.ipxe" {
		t.Errorf("effective manifest: %+v %v", eff, err)
	}
	if err := c.SetSuspended(ctx, "node1", true); err != nil {
		t.Fatal(err)
	}
	st, err := c.Status(ctx)
	if err != nil || st.Version != "test" || st.Manifests != 1 || st.Suspended != 1 || st.Profiles != 1 {
		t.Errorf("Status: %+v %v", st, err)
	}

	evs, next, err := c.Events(ctx, "node1", EventQuery{})
	if err != nil || len(evs) == 0 || next == "" {
		t.Fatalf("Events: %+v %q %v", evs, next, err)
	}
	// A long poll returns when an event comes.
	go func() {
		time.Sleep(100 * time.Millisecond)
		srv.Events.Add(events.Event{Manifest: "node1", Type: events.TypeSyslog, Message: "hello"})
	}()
	start := time.Now()
	logs, _, err := c.Logs(ctx, "node1", EventQuery{After: next, Wait: 10 * time.Second})
	if err != nil || len(logs) != 1 || logs[0].Message != "hello" || time.Since(start) > 5*time.Second {
		t.Errorf("Logs long poll: %+v %v after %v", logs, err, time.Since(start))
	}

	if _, err := c.Manifest(ctx, "nope", false); !IsNotFound(err) {
		t.Errorf("missing manifest: %v", err)
	}
	c.Authorization = "Bearer wrong"
	if _, err := c.Manifests(ctx); err == nil {
		t.Error("wrong authorization accepted")
	}
}

func TestNewRejectsBadURL(t *testing.T) {
	for _, u := range []string{"", "127.0.0.1:8081", "ftp://x", "http://"} {
		if _, err := New(u, "", ""); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
}
