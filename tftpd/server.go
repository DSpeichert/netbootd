package tftpd

import (
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/DSpeichert/netbootd/config"
	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/internal/ratelog"
	"github.com/DSpeichert/netbootd/metrics"
	"github.com/DSpeichert/netbootd/store"
	"github.com/pin/tftp"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

const (
	// DefaultMaxTransfers bounds concurrent transfers, and
	// DefaultMaxTransfersPerIP those
	// to one address: each holds a UDP socket until it ends, and a client
	// that never ACKs (any spoofed RRQ) holds it until the retries run out.
	DefaultMaxTransfers      = 128
	DefaultMaxTransfersPerIP = 8
	// A boot client on the LAN ACKs within milliseconds: give up on one
	// after about 3 retries of 2 s (plus up to 1 s backoff each) instead of
	// the library's 5 of 5 s.
	packetTimeout = 2 * time.Second
	packetRetries = 3
	// proxyIdleTimeout ends a proxy transfer whose upstream blocks a read
	// for this long (time waiting for the client's ACKs does not count).
	proxyIdleTimeout = 30 * time.Second
)

type Server struct {
	httpClient *http.Client
	tftpServer *tftp.Server

	mu        sync.Mutex
	transfers map[string]int // by client IP
	total     int
	maxTotal  int
	maxPerIP  int
	busyLog   ratelog.Limiter
	// for tests
	proxyIdle time.Duration

	logger   zerolog.Logger
	store    store.Store
	rootPath string
	hints    config.ServerHints
	// Events, if set, records every transfer to a known machine.
	Events *events.Journal
	// Metrics, if set, counts what the server does.
	Metrics *metrics.Metrics
}

func NewServer(store store.Store, rootPath string, hints config.ServerHints) (server *Server, err error) {

	server = &Server{
		httpClient: &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ForceAttemptHTTP2:     true,
			ResponseHeaderTimeout: 15 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          16,
		}},
		transfers: map[string]int{},
		maxTotal:  DefaultMaxTransfers,
		maxPerIP:  DefaultMaxTransfersPerIP,
		proxyIdle: proxyIdleTimeout,
		busyLog:   ratelog.Limiter{Interval: 10 * time.Second},
		logger:    log.With().Str("service", "tftp").Logger(),
		store:     store,
		rootPath:  rootPath,
		hints:     hints,
	}

	server.tftpServer = tftp.NewServer(server.tftpReadHandler, nil)
	server.tftpServer.SetTimeout(packetTimeout)
	server.tftpServer.SetRetries(packetRetries)
	return server, nil
}

func (server *Server) Serve(conn *net.UDPConn) {
	_ = server.tftpServer.Serve(conn)
}

// acquire takes a transfer slot for ip, if one is free.
func (server *Server) acquire(ip string) bool {
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.total >= server.maxTotal || server.transfers[ip] >= server.maxPerIP {
		return false
	}
	server.total++
	server.transfers[ip]++
	return true
}

func (server *Server) release(ip string) {
	server.mu.Lock()
	defer server.mu.Unlock()
	server.total--
	if server.transfers[ip]--; server.transfers[ip] <= 0 {
		delete(server.transfers, ip)
	}
}

// SetLimits sets the caps on concurrent transfers, in total and per client
// IP (values below 1 keep the current ones). Call it before Serve.
func (server *Server) SetLimits(total, perIP int) {
	if total > 0 {
		server.maxTotal = total
	}
	if perIP > 0 {
		server.maxPerIP = perIP
	}
}
