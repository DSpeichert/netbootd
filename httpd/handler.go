package httpd

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"

	"github.com/DSpeichert/netbootd/serve"
)

type Handler struct {
	server *Server
}

func parseIPFromHostPort(hostPort string) (net.IP, error) {
	host, _, err := net.SplitHostPort(hostPort)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil, fmt.Errorf("%s: unable to parse ip", host)
	}
	return ip, nil
}

func parseRemoteIP(r *http.Request) (net.IP, error) {
	return parseIPFromHostPort(r.RemoteAddr)
}

func parseLocalIP(r *http.Request) (net.IP, error) {
	lip, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return nil, errors.New("local address not found in request context")
	}
	if lip == nil {
		return nil, errors.New("nil local address")
	}
	return parseIPFromHostPort(lip.String())
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raddr, err := parseRemoteIP(r)
	if err != nil {
		http.Error(w, "unable to determine remote address: "+err.Error(), http.StatusInternalServerError)
		return
	}
	laddr, err := parseLocalIP(r)
	if err != nil {
		http.Error(w, "unable to determine local address: "+err.Error(), http.StatusInternalServerError)
		return
	}

	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	h.server.logger.Info().
		Str("path", r.RequestURI).
		Str("client", raddr.String()).
		Msg("incoming HTTP request")

	manifestRaddr := raddr
	spoofIPs, ok := r.URL.Query()["spoof"]
	if ok && len(spoofIPs[0]) > 0 {
		manifestRaddr = net.ParseIP(spoofIPs[0])
		if manifestRaddr == nil {
			http.Error(w, "unable to determine host address: invalid ip: "+spoofIPs[0], http.StatusBadRequest)
			return
		}
	}

	manifest := h.server.store.FindByIP(manifestRaddr)
	if manifest == nil {
		h.server.logger.Info().
			Str("path", r.RequestURI).
			Str("client", raddr.String()).
			Str("manifest_for", manifestRaddr.String()).
			Msg("no manifest for client")
		http.Error(w, "no manifest for client: "+raddr.String(), http.StatusNotFound)
		return
	}

	file, err := serve.Resolve(manifest, h.server.rootPath, serve.Request{
		Path:     r.URL.Path,
		LocalIP:  laddr,
		RemoteIP: raddr,
		HttpBaseUrl: &url.URL{
			Scheme: "http",
			Host:   r.Host,
		},
		ApiBaseUrl: &url.URL{
			Scheme: "http",
			Host:   net.JoinHostPort(laddr.String(), strconv.Itoa(h.server.hints.ApiPort)),
		},
		SyslogHost: net.JoinHostPort(laddr.String(), strconv.Itoa(h.server.hints.SyslogPort)),
	})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, serve.ErrNotFound) {
			status = http.StatusNotFound
		} else if errors.Is(err, serve.ErrForbidden) {
			status = http.StatusForbidden
		}
		h.server.logger.Error().
			Err(err).
			Str("path", r.URL.Path).
			Str("client", raddr.String()).
			Str("manifest_for", manifestRaddr.String()).
			Int("status", status).
			Msg("cannot serve request")
		http.Error(w, http.StatusText(status), status)
		return
	}

	h.server.logger.Trace().
		Interface("mount", file.Mount).
		Str("kind", string(file.Kind)).
		Msg("resolved request")

	if file.Kind == serve.KindProxy {
		// Resolve already validated the proxy URL, so the director cannot fail.
		director, _ := file.Mount.ProxyDirector()
		rp := httputil.ReverseProxy{Director: director}
		rp.ServeHTTP(w, r)
	} else {
		defer file.Body.Close()
		name := file.Name
		if file.Kind == serve.KindLocalDir {
			// Content-Type follows the requested name, not the file on disk.
			name = r.URL.Path
		}
		http.ServeContent(w, r, name, file.ModTime, file.Body)
	}

	h.server.logger.Info().
		Str("path", r.RequestURI).
		Str("client", raddr.String()).
		Str("manifest_for", manifestRaddr.String()).
		Str("kind", string(file.Kind)).
		Msg("request handled")
}
