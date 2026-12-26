package httpd

import (
	"net"
	"net/http"
	"time"

	"github.com/DSpeichert/netbootd/config"
	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/internal/ratelog"
	"github.com/DSpeichert/netbootd/metrics"
	"github.com/DSpeichert/netbootd/store"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

type Server struct {
	httpClient *http.Client
	httpServer *http.Server

	logger   zerolog.Logger
	store    store.Store
	rootPath string
	hints    config.ServerHints
	// Events, if set, records every request for a known machine.
	Events *events.Journal
	// Metrics, if set, counts what the server does.
	Metrics *metrics.Metrics

	writeTimeout time.Duration
	limits       limits
	// proxyTransport fetches proxy mounts; proxyIdle ends one whose
	// upstream blocks a read this long.
	proxyTransport http.RoundTripper
	proxyIdle      time.Duration
}

const (
	// writeTimeout is how long one write to a client may block: a client
	// that stops reading is dropped then.
	writeTimeout = 30 * time.Second
	// maxConns bounds open connections, and maxConnsPerIP those from one
	// address; connections over either are closed at once.
	maxConns      = 512
	maxConnsPerIP = 32
)

func NewServer(store store.Store, rootPath string, hints config.ServerHints) (server *Server, err error) {

	server = &Server{
		httpServer: &http.Server{
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       10 * time.Second,
			MaxHeaderBytes:    1 << 20,
			IdleTimeout:       10 * time.Second,
		},
		writeTimeout: writeTimeout,
		proxyTransport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ForceAttemptHTTP2:     true,
			ResponseHeaderTimeout: 15 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          16,
		},
		proxyIdle: 30 * time.Second,
		limits:    limits{total: maxConns, perIP: maxConnsPerIP},
		logger:    log.With().Str("service", "http").Logger(),
		store:     store,
		rootPath:  rootPath,
		hints:     hints,
	}

	server.httpServer.Handler = Handler{server: server}
	refusedLog := &ratelog.Limiter{Interval: 10 * time.Second}
	server.limits.refused = func(ip string) {
		if ok, more := refusedLog.Allow(); ok {
			server.logger.Warn().Str("client", ip).Int("more_refused", more).
				Msg("connection refused: too many open connections")
		}
	}

	return server, nil
}

func (server *Server) Serve(l net.Listener) error {
	return server.httpServer.Serve(server.limits.listener(l))
}
