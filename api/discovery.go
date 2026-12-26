package api

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/DSpeichert/netbootd/discovery"
	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/manifest"
	"github.com/DSpeichert/netbootd/store"
	"github.com/gorilla/mux"
)

// AttachRequest is the body of POST /api/discovered/{mac}/attach.
type AttachRequest struct {
	// Profile to attach the machine to; required.
	Profile string `json:"profile" yaml:"profile"`
	// ID of the new manifest; default: the hostname, else "mac-" and the MAC.
	ID string `json:"id" yaml:"id"`
	// Hostname; default: the one the client sent, else the ID.
	Hostname string `json:"hostname" yaml:"hostname"`
	// IPv4 address, with or without a prefix length; default: the next free
	// address of the profile's pool. Without a prefix length, the pool's is
	// used.
	IPv4 string `json:"ipv4" yaml:"ipv4"`
}

// discovered lists the discovered clients that still have no manifest,
// forgetting the others: a manifest made another way (PUT, -m) does not
// tell the registry.
func (server *Server) discovered() []discovery.Client {
	list := server.Discovered.List()
	unknown := list[:0]
	for _, c := range list {
		if mac, err := net.ParseMAC(c.MAC); err == nil && server.store.FindByMAC(mac) != nil {
			server.Discovered.Forget(c.MAC)
			continue
		}
		unknown = append(unknown, c)
	}
	return unknown
}

func (server *Server) registerDiscovery(r *mux.Router, authorization string) {
	// GET /api/discovered
	r.HandleFunc("/api/discovered", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r, authorization) {
			return
		}
		writeMarshalled(w, r, server.discovered())
	}).Methods("GET")

	// DELETE /api/discovered/{mac}
	r.HandleFunc("/api/discovered/{mac}", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r, authorization) {
			return
		}
		mac, err := parseMAC(mux.Vars(r)["mac"])
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		server.Discovered.Forget(mac.String())
		w.WriteHeader(http.StatusNoContent)
	}).Methods("DELETE")

	// POST /api/discovered/{mac}/attach
	r.HandleFunc("/api/discovered/{mac}/attach", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r, authorization) {
			return
		}
		mac, err := parseMAC(mux.Vars(r)["mac"])
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		buf, ok := readBody(w, r)
		if !ok {
			return
		}
		var req AttachRequest
		if isJSON(r) {
			// {"ip": ...} must not fall back to a pool address
			err = decodeJSONStrict(buf, &req)
		} else {
			err = decodeYAMLStrict(buf, &req)
		}
		if err != nil {
			http.Error(w, "error parsing request: "+err.Error(), http.StatusBadRequest)
			return
		}
		m, status, err := server.attach(mac, req)
		if err != nil {
			http.Error(w, err.Error(), status)
			return
		}
		writeMarshalledStatus(w, r, http.StatusCreated, m)
	}).Methods("POST")
}

// attach makes a manifest for mac from req, returning it, or an HTTP status
// and an error.
func (server *Server) attach(mac net.HardwareAddr, req AttachRequest) (*manifest.Manifest, int, error) {
	server.writeMu.Lock()
	defer server.writeMu.Unlock()
	st := server.store

	p := st.FindProfile(req.Profile)
	if p == nil {
		return nil, http.StatusBadRequest, fmt.Errorf("profile %q does not exist", req.Profile)
	}
	if m := st.FindByMAC(mac); m != nil {
		return nil, http.StatusConflict, fmt.Errorf("MAC %s already belongs to manifest %q", mac, m.ID)
	}
	seen, _ := server.Discovered.Get(mac.String())

	hostname := req.Hostname
	if hostname == "" && store.ValidID(seen.Hostname) {
		hostname = seen.Hostname
	}
	id := req.ID
	if id == "" && store.ValidID(hostname) && len(hostname) <= maxDefaultIDLen {
		id = hostname
	}
	if id == "" {
		id = "mac-" + strings.ReplaceAll(mac.String(), ":", "")
	}
	if !store.ValidID(id) {
		return nil, http.StatusBadRequest, fmt.Errorf("manifest ID %q must consist of letters, digits, '.', '_' and '-'", id)
	}
	if hostname == "" {
		hostname = id
	}
	if m := st.Find(id); m != nil {
		return nil, http.StatusConflict, fmt.Errorf("manifest %q already exists", id)
	}

	ipv4, status, err := attachAddress(st, p, req.IPv4)
	if err != nil {
		return nil, status, err
	}

	m := manifest.Manifest{
		ID:       id,
		IPv4:     ipv4,
		Hostname: hostname,
		MAC:      []manifest.HardwareAddr{manifest.HardwareAddr(mac)},
		Profile:  p.ID,
	}
	if err := st.PutManifest(m); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrInvalidManifest) {
			status = http.StatusBadRequest
		}
		return nil, status, fmt.Errorf("error storing manifest: %w", err)
	}
	server.Discovered.Forget(mac.String())
	server.Events.Add(events.Event{
		Manifest: id,
		Type:     events.TypeAttach,
		Message:  "attached to profile " + p.ID,
		Fields:   map[string]string{"profile": p.ID, "mac": mac.String(), "ip": ipv4.String()},
	})
	return &m, 0, nil
}

// attachAddress picks the address of a machine attached to p: requested, if
// given, else the next free address of p's pool.
func attachAddress(st store.Store, p *manifest.Profile, requested string) (manifest.IPWithNet, int, error) {
	if requested == "" {
		ip, err := store.NextFreeIP(st, p)
		if err != nil {
			return manifest.IPWithNet{}, http.StatusConflict, err
		}
		return p.Pool.Address(ip), 0, nil
	}
	var addr manifest.IPWithNet
	if strings.Contains(requested, "/") {
		if err := addr.UnmarshalText([]byte(requested)); err != nil || addr.IP.To4() == nil {
			return addr, http.StatusBadRequest, fmt.Errorf("invalid IPv4 address %q", requested)
		}
		addr.IP = addr.IP.To4()
		if len(addr.Net.Mask) == net.IPv6len { // ::ffff:a.b.c.d/n: keep the IPv4 part of the mask
			addr.Net.Mask = addr.Net.Mask[12:]
			addr.Net.IP = addr.Net.IP.To4()
		}
	} else {
		ip := net.ParseIP(requested).To4()
		if ip == nil {
			return addr, http.StatusBadRequest, fmt.Errorf("invalid IPv4 address %q", requested)
		}
		if p.Pool == nil || !p.Pool.Start.Net.Contains(ip) {
			return addr, http.StatusBadRequest, fmt.Errorf("address %s needs a prefix length (e.g. %s/24): it is not in the network of profile %q's pool", ip, ip, p.ID)
		}
		addr = p.Pool.Address(ip)
	}
	if err := addr.CheckHost(); err != nil {
		return addr, http.StatusBadRequest, err
	}
	if m := st.FindByIP(addr.IP); m != nil {
		return addr, http.StatusConflict, fmt.Errorf("address %s already belongs to manifest %q", addr.IP, m.ID)
	}
	return addr, 0, nil
}

// maxDefaultIDLen bounds a hostname taken as a manifest ID: longer ones
// (a client sends up to 255 bytes) make a file name the disk store may not
// be able to create, so the ID falls back to the MAC.
const maxDefaultIDLen = 63

// parseMAC parses a MAC address from a URL; only 6-byte (Ethernet) ones,
// the only kind the DHCP server answers, are accepted.
func parseMAC(s string) (net.HardwareAddr, error) {
	mac, err := net.ParseMAC(s)
	if err != nil {
		return nil, fmt.Errorf("invalid MAC address: %w", err)
	}
	if len(mac) != 6 {
		return nil, fmt.Errorf("invalid MAC address %q: not a 6-byte Ethernet address", s)
	}
	return mac, nil
}
