package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/DSpeichert/netbootd/manifest"
	"github.com/DSpeichert/netbootd/store"
	"github.com/gorilla/mux"
	"gopkg.in/yaml.v2"
)

// maxBodyBytes bounds manifest and profile request bodies.
const maxBodyBytes = 1 << 20

// decodeJSONStrict decodes exactly one JSON value from buf into v, refusing
// unknown keys (a misspelt key must not be dropped silently) and anything
// after the value, as json.Unmarshal does.
func decodeJSONStrict(buf []byte, v interface{}) error {
	dec := json.NewDecoder(bytes.NewReader(buf))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected data after the JSON value")
	}
	return nil
}

// decodeYAMLStrict decodes one YAML document from buf into v, refusing
// unknown keys (such as the capitalised ones of JSON sent without its
// Content-Type) and a second document, as decodeJSONStrict refuses data
// after the value. v is left alone for an empty body or any spelling of null
// (null, ~, Null, NULL), which yaml.v2 otherwise decodes as a zero value; a
// pointer to a pointer so stays nil.
func decodeYAMLStrict(buf []byte, v interface{}) error {
	var probe interface{}
	if err := yaml.Unmarshal(buf, &probe); err == nil && probe == nil {
		return nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(buf))
	dec.SetStrict(true)
	if err := dec.Decode(v); err != nil {
		if err == io.EOF {
			return nil
		}
		return err
	}
	var rest interface{}
	if err := dec.Decode(&rest); err != io.EOF {
		return errors.New("unexpected second YAML document")
	}
	return nil
}

// readBody reads a request body of at most maxBodyBytes, answering 413 or
// 400 if it cannot.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	buf, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		status := http.StatusBadRequest
		if errors.As(err, new(*http.MaxBytesError)) {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, "error reading request body: "+err.Error(), status)
		return nil, false
	}
	return buf, true
}

// isJSON reports whether the request body is JSON by its Content-Type
// (parameters such as charset are allowed); anything else is YAML.
func isJSON(r *http.Request) bool {
	t, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && t == "application/json"
}

// authorized checks the API's Authorization header, answering 403 if wrong.
func authorized(w http.ResponseWriter, r *http.Request, authorization string) bool {
	if authorization != r.Header.Get("Authorization") {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return false
	}
	return true
}

func (server *Server) registerProfiles(r *mux.Router, authorization, rootPath string) {
	// GET /api/profiles
	r.HandleFunc("/api/profiles", func(w http.ResponseWriter, r *http.Request) {
		if authorized(w, r, authorization) {
			writeMarshalled(w, r, server.store.GetAllProfiles())
		}
	}).Methods("GET")

	// GET /api/profiles/{id}
	r.HandleFunc("/api/profiles/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r, authorization) {
			return
		}
		p := server.store.FindProfile(mux.Vars(r)["id"])
		if p == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		writeMarshalled(w, r, p)
	}).Methods("GET")

	// PUT /api/profiles/{id}
	r.HandleFunc("/api/profiles/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r, authorization) {
			return
		}
		id := mux.Vars(r)["id"]
		buf, ok := readBody(w, r)
		if !ok {
			return
		}
		// Decoded through a pointer, which an empty body or null leaves nil: a
		// PUT that lost its body must not empty a profile many machines use.
		var pp *manifest.Profile
		var err error
		if isJSON(r) {
			err = decodeJSONStrict(buf, &pp)
		} else {
			err = decodeYAMLStrict(buf, &pp)
		}
		if err == nil && pp == nil {
			err = errors.New("empty profile: send at least its id ({} in JSON) to store an empty one")
		}
		var p manifest.Profile
		if pp != nil {
			p = *pp
		}
		if err == nil {
			if p.ID == "" { // the body may leave the ID to the path
				p.ID = id
			}
			if p.ID != id {
				err = errors.New("the ID in the body differs from the path")
			} else {
				err = p.Validate(rootPath)
			}
		}
		if err != nil {
			http.Error(w, "error loading profile: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := server.store.PutProfile(p); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, store.ErrInvalidManifest) {
				status = http.StatusBadRequest
			}
			http.Error(w, "error storing profile: "+err.Error(), status)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}).Methods("PUT")

	// DELETE /api/profiles/{id}
	r.HandleFunc("/api/profiles/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r, authorization) {
			return
		}
		if err := server.store.ForgetProfile(mux.Vars(r)["id"]); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, store.ErrProfileInUse) {
				status = http.StatusConflict
			}
			http.Error(w, "error forgetting profile: "+err.Error(), status)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}).Methods("DELETE")

	// GET /api/profiles/{id}/next-ip
	r.HandleFunc("/api/profiles/{id}/next-ip", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r, authorization) {
			return
		}
		p := server.store.FindProfile(mux.Vars(r)["id"])
		if p == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		ip, err := store.NextFreeIP(server.store, p)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		writeMarshalled(w, r, map[string]string{"ip": p.Pool.Address(ip).String()})
	}).Methods("GET")
}
