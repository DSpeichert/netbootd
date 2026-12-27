// Package metrics counts what netbootd's servers do, for Prometheus. A nil
// *Metrics counts nothing, so servers can hold one unconditionally.
package metrics

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds netbootd's collectors in a registry of its own.
type Metrics struct {
	registry *prometheus.Registry

	dhcpReplies   *prometheus.CounterVec
	dhcpIgnored   *prometheus.CounterVec
	transfers     *prometheus.CounterVec
	bytesSent     *prometheus.CounterVec
	httpResponses *prometheus.CounterVec
	syslog        *prometheus.CounterVec
	reports       prometheus.Counter
	bootSeconds   prometheus.Histogram

	mu        sync.Mutex
	bootStart map[string]time.Time // per manifest: when its current network boot started, until its next report
}

// Gauges reads the current sizes for the gauges at scrape time.
type Gauges struct {
	Manifests  func() (total, suspended int)
	Profiles   func() int
	Discovered func() int
}

// New makes a Metrics whose gauges read from g (any of its funcs may be nil).
func New(g Gauges) *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		dhcpReplies: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "netbootd_dhcp_replies_total", Help: "DHCP replies sent, by message type.",
		}, []string{"type"}),
		dhcpIgnored: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "netbootd_dhcp_ignored_total", Help: "DHCP requests not answered, by reason.",
		}, []string{"reason"}),
		transfers: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "netbootd_transfers_total", Help: "TFTP and HTTP requests, by protocol, mount kind and result (ok or error).",
		}, []string{"protocol", "kind", "result"}),
		bytesSent: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "netbootd_transfer_bytes_total", Help: "Bytes sent in TFTP and HTTP responses, by protocol and mount kind.",
		}, []string{"protocol", "kind"}),
		httpResponses: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "netbootd_http_responses_total", Help: "HTTP responses, by status code.",
		}, []string{"code"}),
		syslog: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "netbootd_syslog_messages_total", Help: "Syslog messages received, by whether a manifest has the sender's address.",
		}, []string{"attributed"}),
		reports: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "netbootd_reports_total", Help: "Statuses machines reported through /api/self/report.",
		}),
		bootSeconds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "netbootd_boot_to_report_seconds",
			Help:    "Time from the start of a network boot (a DHCP reply giving PXE, UEFI HTTP boot or U-Boot firmware a boot file, or iPXE one when no boot is being timed or the timed one started more than 2 minutes earlier) to the machine's next report through /api/self/report.",
			Buckets: []float64{30, 60, 120, 300, 600, 900, 1200, 1800, 2700, 3600, 7200},
		}),
		bootStart: map[string]time.Time{},
	}
	m.registry.MustRegister(m.dhcpReplies, m.dhcpIgnored, m.transfers, m.bytesSent, m.httpResponses, m.syslog,
		m.reports, m.bootSeconds,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	if g.Manifests != nil {
		m.registry.MustRegister(manifestsCollector(g.Manifests))
	}
	if g.Profiles != nil {
		m.registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "netbootd_profiles", Help: "Profiles in the store."},
			func() float64 { return float64(g.Profiles()) }))
	}
	if g.Discovered != nil {
		m.registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "netbootd_discovered_clients", Help: "DHCP clients no manifest has, as remembered (see discovery.limit).",
		}, func() float64 { return float64(g.Discovered()) }))
	}
	return m
}

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	if m == nil {
		return http.NotFoundHandler()
	}
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// Boot tells what a DHCP reply means for the boot clock.
type Boot int

const (
	// NoBoot: the reply gave no boot file (a lease renewal, a suspended
	// manifest).
	NoBoot Boot = iota
	// FirmwareBoot: it gave the machine's boot firmware (PXE, UEFI HTTP
	// boot or U-Boot, by vendor class) a boot file, which (re)starts the
	// clock.
	FirmwareBoot
	// IPXEBoot: it gave iPXE a boot file. That starts the clock unless the
	// clock was started within ChainWindow: iPXE chainloaded by the
	// firmware is the same boot, an iPXE boot ROM a new one.
	IPXEBoot
)

// ChainWindow is how long after the boot clock started an iPXE reply still
// counts as part of it.
const ChainWindow = 2 * time.Minute

// DHCPReply counts a reply of a message type (OFFER, ACK) sent for manifest,
// and (re)starts manifest's boot clock as boot says; its next report stops it.
func (m *Metrics) DHCPReply(manifest, messageType string, boot Boot) {
	if m == nil {
		return
	}
	m.dhcpReplies.WithLabelValues(messageType).Inc()
	if boot == NoBoot {
		return
	}
	now := time.Now()
	m.mu.Lock()
	if start, ok := m.bootStart[manifest]; boot == FirmwareBoot || !ok || now.Sub(start) > ChainWindow {
		m.bootStart[manifest] = now
	}
	m.mu.Unlock()
}

// DHCPIgnored counts a request not answered: "unknown_mac", "other_server" etc.
func (m *Metrics) DHCPIgnored(reason string) {
	if m != nil {
		m.dhcpIgnored.WithLabelValues(reason).Inc()
	}
}

// Transfer counts a TFTP or HTTP request ("tftp", "http") from a mount kind
// (empty when nothing was resolved), with the bytes sent.
func (m *Metrics) Transfer(protocol, kind string, ok bool, sent int64) {
	if m == nil {
		return
	}
	if kind == "" {
		kind = "none"
	}
	result := "ok"
	if !ok {
		result = "error"
	}
	m.transfers.WithLabelValues(protocol, kind, result).Inc()
	if sent > 0 {
		m.bytesSent.WithLabelValues(protocol, kind).Add(float64(sent))
	}
}

// HTTPResponse counts an HTTP response by status code (0: none written).
func (m *Metrics) HTTPResponse(code int) {
	if m != nil {
		m.httpResponses.WithLabelValues(strconv.Itoa(code)).Inc()
	}
}

// Syslog counts a syslog message, attributed to a manifest or not.
func (m *Metrics) Syslog(attributed bool) {
	if m != nil {
		m.syslog.WithLabelValues(strconv.FormatBool(attributed)).Inc()
	}
}

// Report counts a status reported for manifest and, if its boot clock runs,
// observes the time since its boot started and stops the clock.
func (m *Metrics) Report(manifest string) {
	if m == nil {
		return
	}
	m.reports.Inc()
	m.mu.Lock()
	start, ok := m.bootStart[manifest]
	delete(m.bootStart, manifest)
	m.mu.Unlock()
	if ok {
		m.bootSeconds.Observe(time.Since(start).Seconds())
	}
}

// Forget drops what is kept for a deleted manifest.
func (m *Metrics) Forget(manifest string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	delete(m.bootStart, manifest)
	m.mu.Unlock()
}

var (
	manifestsDesc = prometheus.NewDesc("netbootd_manifests", "Manifests in the store.", nil, nil)
	suspendedDesc = prometheus.NewDesc("netbootd_manifests_suspended", "Manifests with boot suspended.", nil, nil)
)

// manifestsCollector reports both manifest gauges from one call of count,
// which may read every manifest from the store.
type manifestsCollector func() (total, suspended int)

func (c manifestsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- manifestsDesc
	ch <- suspendedDesc
}

func (c manifestsCollector) Collect(ch chan<- prometheus.Metric) {
	total, suspended := c()
	ch <- prometheus.MustNewConstMetric(manifestsDesc, prometheus.GaugeValue, float64(total))
	ch <- prometheus.MustNewConstMetric(suspendedDesc, prometheus.GaugeValue, float64(suspended))
}
