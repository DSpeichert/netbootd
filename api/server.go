package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/DSpeichert/netbootd/discovery"
	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/manifest"
	"github.com/DSpeichert/netbootd/metrics"
	"github.com/DSpeichert/netbootd/store"
	// storepkg is an alias for the same package: NewServer's "store" parameter
	// shadows the package name within its body, so ErrInvalidManifest needs a
	// distinct identifier to reference.
	storepkg "github.com/DSpeichert/netbootd/store"
	"github.com/gorilla/mux"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"gopkg.in/yaml.v2"
)

type Server struct {
	router     *mux.Router
	httpServer *http.Server

	logger zerolog.Logger
	store  store.Store
	// Events backs the events and logs endpoints and records self calls.
	// Without it those endpoints answer 404.
	Events *events.Journal
	// Discovered lists DHCP clients no manifest has; nil lists none.
	Discovered *discovery.Registry
	// Metrics is served at /metrics and counts reports; nil: 404.
	Metrics *metrics.Metrics

	// Version and Started are reported by GET /api/status, with Config's
	// result (the server's configuration, without secrets) if set.
	Version string
	Started time.Time
	Config  func() map[string]interface{}

	// writeMu serializes every manifest write (PUTs, DELETEs, attaches,
	// suspends), so that what attach checks (ID, MAC, address free) still
	// holds when it stores.
	writeMu sync.Mutex
}

// NewServer set up HTTP API server instance
// If authorization is passed, requires privileged operation callers to present Authorization header with this content.
func NewServer(store store.Store, authorization, rootPath string) (server *Server, err error) {
	r := mux.NewRouter()

	server = &Server{
		router: r,
		httpServer: &http.Server{
			Handler:        r,
			WriteTimeout:   10 * time.Second,
			ReadTimeout:    10 * time.Second,
			MaxHeaderBytes: 1 << 20,
			IdleTimeout:    10 * time.Second,
		},
		logger: log.With().Str("service", "api").Logger(),
		store:  store,
	}

	// custom server header
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Server", "netbootd")
			next.ServeHTTP(w, r)
		})
	})

	// custom logging middleware
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			next.ServeHTTP(w, r)
			stop := time.Now()
			server.logger.Info().
				Int64("latency", stop.Sub(start).Microseconds()).
				Str("ip", r.RemoteAddr).
				Str("uri", r.RequestURI).
				Str("method", r.Method).
				Msg("request completed")
		})
	})

	// GET /api/manifests/{id}
	r.HandleFunc("/api/manifests/{id}", func(w http.ResponseWriter, r *http.Request) {
		if authorization != r.Header.Get("Authorization") {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		vars := mux.Vars(r)
		m := store.Find(vars["id"])
		if m == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if queryFirst(r, "effective") == "true" { // as the servers use it, with its profile merged
			m = storepkg.Effective(store, m)
		}
		var b []byte
		var err error
		if strings.Contains(r.Header.Get("Accept"), "application/json") {
			w.Header().Set("Content-Type", "application/json")
			b, err = json.Marshal(m)
		} else {
			w.Header().Set("Content-Type", "text/yaml")
			b, err = yaml.Marshal(m)
		}
		if err != nil {
			http.Error(w, "error marshalling manifest: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write(b)
	}).Methods("GET")

	// GET /api/manifests
	r.HandleFunc("/api/manifests", func(w http.ResponseWriter, r *http.Request) {
		if authorization != r.Header.Get("Authorization") {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		var b []byte
		var err error
		if strings.Contains(r.Header.Get("Accept"), "application/json") {
			w.Header().Set("Content-Type", "application/json")
			b, err = json.Marshal(store.GetAll())
		} else {
			w.Header().Set("Content-Type", "text/yaml")
			b, err = yaml.Marshal(store.GetAll())
		}
		if err != nil {
			http.Error(w, "error marshalling manifests: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write(b)
	}).Methods("GET")

	// PUT /api/manifests/{id}
	r.HandleFunc("/api/manifests/{id}", func(w http.ResponseWriter, r *http.Request) {
		if authorization != r.Header.Get("Authorization") {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		buf, ok := readBody(w, r)
		if !ok {
			return
		}
		var err error
		var m manifest.Manifest
		if isJSON(r) {
			m, err = manifest.ManifestFromJson(buf, rootPath)
			if err != nil {
				http.Error(w, "error loading manifest from json: "+err.Error(), http.StatusBadRequest)
				return
			}
		} else {
			m, err = manifest.ManifestFromYaml(buf, rootPath)
			if err != nil {
				http.Error(w, "error loading manifest from yaml: "+err.Error(), http.StatusBadRequest)
				return
			}
		}
		// Stored under the body's ID: it must be the one the path names.
		if m.ID != mux.Vars(r)["id"] {
			http.Error(w, "the ID in the body differs from the path", http.StatusBadRequest)
			return
		}
		server.writeMu.Lock()
		err = store.PutManifest(m)
		server.writeMu.Unlock()
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, storepkg.ErrInvalidManifest) {
				status = http.StatusBadRequest
			}
			http.Error(w, "error storing manifest: "+err.Error(), status)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}).Methods("PUT")

	// DELETE /api/manifests/{id}
	r.HandleFunc("/api/manifests/{id}", func(w http.ResponseWriter, r *http.Request) {
		if authorization != r.Header.Get("Authorization") {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		vars := mux.Vars(r)
		server.writeMu.Lock()
		defer server.writeMu.Unlock()
		if err := store.ForgetManifest(vars["id"]); err != nil {
			http.Error(w, "error forgetting manifest: "+err.Error(), http.StatusInternalServerError)
			return
		}
		server.Events.Forget(vars["id"])
		server.Metrics.Forget(vars["id"])

		w.WriteHeader(http.StatusNoContent)
	}).Methods("DELETE")

	server.registerProfiles(r, authorization, rootPath)
	server.registerDiscovery(r, authorization)
	server.registerAdmin(r, authorization)

	// GET /metrics (Prometheus)
	r.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		if authorized(w, r, authorization) {
			server.Metrics.Handler().ServeHTTP(w, r)
		}
	}).Methods("GET")

	// GET|POST /api/self/suspend-boot
	r.HandleFunc("/api/self/suspend-boot", func(w http.ResponseWriter, r *http.Request) {
		m, spoofed := server.selfManifest(w, r, authorization)
		if m == nil {
			return
		}
		server.writeMu.Lock()
		defer server.writeMu.Unlock()
		if err := server.store.SetSuspended(m.ID, true); err != nil {
			http.Error(w, "error suspending boot: "+err.Error(), http.StatusInternalServerError)
			return
		}
		server.Events.Add(selfEvent(m.ID, events.TypeSuspend, "boot suspended", r, spoofed))

		w.WriteHeader(http.StatusOK)
	}).Methods("GET", "POST")

	// GET|POST /api/self/unsuspend-boot
	r.HandleFunc("/api/self/unsuspend-boot", func(w http.ResponseWriter, r *http.Request) {
		m, spoofed := server.selfManifest(w, r, authorization)
		if m == nil {
			return
		}
		server.writeMu.Lock()
		defer server.writeMu.Unlock()
		if err := server.store.SetSuspended(m.ID, false); err != nil {
			http.Error(w, "error unsuspending boot: "+err.Error(), http.StatusInternalServerError)
			return
		}
		server.Events.Add(selfEvent(m.ID, events.TypeUnsuspend, "boot unsuspended", r, spoofed))

		w.WriteHeader(http.StatusOK)
	}).Methods("GET", "POST")

	// GET /api/self/manifest
	r.HandleFunc("/api/self/manifest", func(w http.ResponseWriter, r *http.Request) {
		m, _ := server.selfManifest(w, r, authorization)
		if m == nil {
			return
		}
		var b []byte
		var err error
		if strings.Contains(r.Header.Get("Accept"), "application/json") {
			w.Header().Set("Content-Type", "application/json")
			b, err = json.Marshal(m)
		} else {
			w.Header().Set("Content-Type", "text/yaml")
			b, err = yaml.Marshal(m)
		}
		if err != nil {
			http.Error(w, "error marshalling manifest: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write(b)
	}).Methods("GET")

	// GET|POST /api/self/report?status=...
	r.HandleFunc("/api/self/report", func(w http.ResponseWriter, r *http.Request) {
		status := queryFirst(r, "status")
		if status == "" || len(status) > maxReportLength {
			http.Error(w, fmt.Sprintf("status parameter must have 1 to %d bytes", maxReportLength), http.StatusBadRequest)
			return
		}
		m, spoofed := server.selfManifest(w, r, authorization)
		if m == nil {
			return
		}
		server.Events.Add(selfEvent(m.ID, events.TypeReport, status, r, spoofed))
		server.Metrics.Report(m.ID)
		w.WriteHeader(http.StatusOK)
	}).Methods("GET", "POST")

	// GET /api/manifests/{id}/events
	r.HandleFunc("/api/manifests/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		if authorization != r.Header.Get("Authorization") {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		list, ok := server.queryEvents(w, r, nil)
		if !ok {
			return
		}
		writeMarshalled(w, r, list)
	}).Methods("GET")

	// GET /api/manifests/{id}/logs
	r.HandleFunc("/api/manifests/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		if authorization != r.Header.Get("Authorization") {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		list, ok := server.queryEvents(w, r, []string{events.TypeSyslog})
		if !ok {
			return
		}
		if strings.Contains(r.Header.Get("Accept"), "application/json") {
			writeMarshalled(w, r, list)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		for _, e := range list {
			w.Write([]byte(formatLogLine(e)))
		}
	}).Methods("GET")

	return server, nil
}

func (server *Server) Serve(l net.Listener) error {
	return server.httpServer.Serve(l)
}

func (server *Server) ServeTLS(l net.Listener, certFile string, keyFile string) error {
	return server.httpServer.ServeTLS(l, certFile, keyFile)
}

func queryFirst(r *http.Request, k string) string {
	keys, ok := r.URL.Query()[k]
	if !ok || len(keys[0]) < 1 {
		return ""
	}
	return keys[0]
}
