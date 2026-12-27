package metrics

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestCounters(t *testing.T) {
	m := New(Gauges{
		Manifests:  func() (int, int) { return 3, 1 },
		Profiles:   func() int { return 2 },
		Discovered: func() int { return 5 },
	})
	m.DHCPReply("a", "OFFER", FirmwareBoot)
	m.DHCPReply("a", "ACK", FirmwareBoot)
	m.DHCPIgnored("unknown_mac")
	m.Transfer("tftp", "content", true, 100)
	m.Transfer("http", "", false, 0)
	m.HTTPResponse(404)
	m.Syslog(true)
	m.Syslog(false)

	if v := testutil.ToFloat64(m.dhcpReplies.WithLabelValues("ACK")); v != 1 {
		t.Errorf("ACK replies: %v", v)
	}
	if v := testutil.ToFloat64(m.bytesSent.WithLabelValues("tftp", "content")); v != 100 {
		t.Errorf("bytes: %v", v)
	}
	if v := testutil.ToFloat64(m.transfers.WithLabelValues("http", "none", "error")); v != 1 {
		t.Errorf("failed http transfers: %v", v)
	}

	m.mu.Lock()
	m.bootStart["a"] = time.Now().Add(-90 * time.Second)
	m.mu.Unlock()
	m.Report("a")
	m.Report("a") // no DHCP since the last report: nothing to observe
	if n := testutil.CollectAndCount(m.bootSeconds); n != 1 {
		t.Fatalf("histogram series: %d", n)
	}
	if v := testutil.ToFloat64(m.reports); v != 2 {
		t.Errorf("reports: %v", v)
	}

	w := httptest.NewRecorder()
	m.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	body := w.Body.String()
	for _, want := range []string{
		`netbootd_dhcp_ignored_total{reason="unknown_mac"} 1`,
		`netbootd_http_responses_total{code="404"} 1`,
		`netbootd_syslog_messages_total{attributed="false"} 1`,
		"netbootd_manifests 3", "netbootd_manifests_suspended 1", "netbootd_profiles 2", "netbootd_discovered_clients 5",
		"netbootd_boot_to_report_seconds_count 1", `netbootd_boot_to_report_seconds_bucket{le="120"} 1`,
		`netbootd_boot_to_report_seconds_bucket{le="60"} 0`,
		"go_goroutines",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}

	m.DHCPReply("b", "OFFER", FirmwareBoot)
	m.Forget("b")
	m.mu.Lock()
	_, kept := m.bootStart["b"]
	m.mu.Unlock()
	if kept {
		t.Error("Forget kept the boot start")
	}
}

func TestNil(t *testing.T) {
	var m *Metrics
	m.DHCPReply("a", "OFFER", FirmwareBoot)
	m.DHCPIgnored("x")
	m.Transfer("tftp", "", true, 1)
	m.HTTPResponse(200)
	m.Syslog(true)
	m.Report("a")
	m.Forget("a")
	w := httptest.NewRecorder()
	m.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if w.Code != 404 {
		t.Fatalf("nil handler: %d", w.Code)
	}
}

func TestBootClock(t *testing.T) {
	m := New(Gauges{})
	m.DHCPReply("a", "ACK", FirmwareBoot) // firmware boot
	m.Report("a")
	m.DHCPReply("a", "ACK", NoBoot) // the installed OS renews its lease
	m.Report("a")                   // no boot since the last report: nothing observed
	m.DHCPReply("a", "ACK", FirmwareBoot)
	m.mu.Lock()
	m.bootStart["a"] = m.bootStart["a"].Add(-90 * time.Second)
	m.mu.Unlock()
	m.Report("a")
	w := httptest.NewRecorder()
	m.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{"netbootd_boot_to_report_seconds_count 2", `netbootd_boot_to_report_seconds_bucket{le="60"} 1`,
		`netbootd_boot_to_report_seconds_bucket{le="120"} 2`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestManifestGaugesOneRead(t *testing.T) {
	calls := 0
	m := New(Gauges{Manifests: func() (int, int) { calls++; return 4, 1 }})
	w := httptest.NewRecorder()
	m.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if calls != 1 || !strings.Contains(w.Body.String(), "netbootd_manifests 4") || !strings.Contains(w.Body.String(), "netbootd_manifests_suspended 1") {
		t.Fatalf("%d reads:\n%s", calls, w.Body)
	}
}

func TestBootClockIPXE(t *testing.T) {
	m := New(Gauges{})
	m.DHCPReply("a", "ACK", FirmwareBoot)
	m.mu.Lock()
	start := m.bootStart["a"]
	m.mu.Unlock()
	m.DHCPReply("a", "ACK", IPXEBoot) // chainloaded iPXE: the same boot
	m.mu.Lock()
	same := m.bootStart["a"].Equal(start)
	m.bootStart["a"] = start.Add(-ChainWindow - time.Second)
	m.mu.Unlock()
	if !same {
		t.Fatal("chainloaded iPXE restarted the clock")
	}
	m.DHCPReply("a", "ACK", IPXEBoot)   // long after: an iPXE boot ROM, a new boot
	m.DHCPReply("b", "OFFER", IPXEBoot) // iPXE ROM, no firmware reply at all
	m.mu.Lock()
	defer m.mu.Unlock()
	if time.Since(m.bootStart["a"]) > time.Minute || m.bootStart["b"].IsZero() {
		t.Fatalf("iPXE boot ROM not timed: %v", m.bootStart)
	}
}
