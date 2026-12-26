package httpd

import (
	"net"
	"net/http"
	"time"

	"github.com/DSpeichert/netbootd/config"
	"github.com/DSpeichert/netbootd/events"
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
}

func NewServer(store store.Store, rootPath string, hints config.ServerHints) (server *Server, err error) {

	server = &Server{
		httpServer: &http.Server{
			ReadTimeout:    10 * time.Second,
			MaxHeaderBytes: 1 << 20,
			IdleTimeout:    10 * time.Second,
		},
		logger:   log.With().Str("service", "http").Logger(),
		store:    store,
		rootPath: rootPath,
		hints:    hints,
	}

	server.httpServer.Handler = Handler{server: server}

	return server, nil
}

func (server *Server) Serve(l net.Listener) error {
	return server.httpServer.Serve(l)
}
