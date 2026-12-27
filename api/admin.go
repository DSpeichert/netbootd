package api

import (
	"net/http"
	"time"

	"github.com/DSpeichert/netbootd/events"
	"github.com/gorilla/mux"
)

// Status is the body of GET /api/status.
type Status struct {
	Version    string    `json:"version" yaml:"version"`
	Started    time.Time `json:"started" yaml:"started"`
	Manifests  int       `json:"manifests" yaml:"manifests"`
	Suspended  int       `json:"suspended" yaml:"suspended"`
	Profiles   int       `json:"profiles" yaml:"profiles"`
	Discovered int       `json:"discovered" yaml:"discovered"`
	// Config is the server's configuration (netbootd.yml, flags), with
	// secrets left out; read only.
	Config map[string]interface{} `json:"config" yaml:"config"`
}

func (server *Server) registerAdmin(r *mux.Router, authorization string) {
	// GET /api/status
	r.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r, authorization) {
			return
		}
		st := Status{Version: server.Version, Started: server.Started, Profiles: len(server.store.GetAllProfiles()),
			Discovered: len(server.discovered())}
		for _, m := range server.store.GetAll() {
			st.Manifests++
			if m.Suspended {
				st.Suspended++
			}
		}
		if server.Config != nil {
			st.Config = server.Config()
		}
		writeMarshalled(w, r, st)
	}).Methods("GET")

	// POST /api/manifests/{id}/suspend-boot and /unsuspend-boot
	for _, op := range []struct {
		path, typ, message string
		suspend            bool
	}{
		{"suspend-boot", events.TypeSuspend, "boot suspended", true},
		{"unsuspend-boot", events.TypeUnsuspend, "boot unsuspended", false},
	} {
		op := op
		r.HandleFunc("/api/manifests/{id}/"+op.path, func(w http.ResponseWriter, r *http.Request) {
			if !authorized(w, r, authorization) {
				return
			}
			id := mux.Vars(r)["id"]
			// Under writeMu, like every manifest write: the Find below
			// and the store then see the same manifest.
			server.writeMu.Lock()
			defer server.writeMu.Unlock()
			if server.store.Find(id) == nil {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			if err := server.store.SetSuspended(id, op.suspend); err != nil {
				http.Error(w, "error storing manifest: "+err.Error(), http.StatusInternalServerError)
				return
			}
			server.Events.Add(events.Event{Manifest: id, Type: op.typ, Message: op.message, Fields: map[string]string{"by": "api"}})
			w.WriteHeader(http.StatusNoContent)
		}).Methods("POST")
	}
}
