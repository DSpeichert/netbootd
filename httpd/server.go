package httpd

import (
	"crypto/subtle"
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
	// authorization, if set, is the Authorization header a ?spoof= request
	// must carry (the API's token).
	authorization   string
	spoofRefusedLog ratelog.Limiter
	// proxyTransport fetches proxy mounts; proxyIdle ends one whose
	// upstream blocks a read this long.
	proxyTransport http.RoundTripper
	proxyIdle      time.Duration
}

const (
	// writeTimeout is how long one write to a client may block: a client
	// that stops reading is dropped then.
	writeTimeout = 30 * time.Second
	// DefaultMaxConns bounds open connections, and DefaultMaxConnsPerIP those from one
	// address; connections over either are closed at once.
	DefaultMaxConns      = 512
	DefaultMaxConnsPerIP = 32
)

func NewServer(store store.Store, rootPath string, hints config.ServerHints) (server *Server, err error) {

	server = &Server{
		httpServer: &http.Server{
			ReadHeaderTimeout: 10 * time.Second,
			// Armed by net/http for every request once it is read (or fails
			// to parse), before any reply: the deadline on the replies
			// net/http writes itself (400, 431, ...) without calling the
			// handler, and on the handler's error responses. The handler
			// moves it on per write (statusRecorder), so it does not cut
			// off long downloads.
			WriteTimeout:   writeTimeout,
			ReadTimeout:    10 * time.Second,
			MaxHeaderBytes: 1 << 20,
			IdleTimeout:    10 * time.Second,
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
		limits:    limits{total: DefaultMaxConns, perIP: DefaultMaxConnsPerIP},
		logger:    log.With().Str("service", "http").Logger(),
		store:     store,
		rootPath:  rootPath,
		hints:     hints,
	}

	server.httpServer.Handler = Handler{server: server}
	server.spoofRefusedLog.Interval = 10 * time.Second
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

// SetAuthorization makes ?spoof= requests carry this Authorization header
// (api.authorization): without it, anyone who can reach the server could read
// what it serves any machine, rendered templates and their vars included. An
// empty value leaves ?spoof= open, as the API does. Call it before Serve.
func (server *Server) SetAuthorization(authorization string) {
	server.authorization = authorization
}

// SetLimits sets the caps on open connections, in total and per client IP
// (values below 1 keep the current ones). Call it before Serve.
func (server *Server) SetLimits(total, perIP int) {
	if total > 0 {
		server.limits.total = total
	}
	if perIP > 0 {
		server.limits.perIP = perIP
	}
}

// setWriteTimeout changes the write timeout (for tests).
func (server *Server) setWriteTimeout(d time.Duration) {
	server.writeTimeout = d
	server.httpServer.WriteTimeout = d
}

// isToken reports, in constant time but for the length, whether header is the
// API token.
func (server *Server) isToken(header string) bool {
	return subtle.ConstantTimeCompare([]byte(header), []byte(server.authorization)) == 1
}
