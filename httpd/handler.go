package httpd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/internal/idle"
	"github.com/DSpeichert/netbootd/serve"
	"github.com/DSpeichert/netbootd/store"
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
	// fail answers a request that no mount is resolved for.
	fail := func(msg string, status int) {
		http.Error(w, msg, status)
		h.server.Metrics.HTTPResponse(status)
		h.server.Metrics.Transfer("http", "", false, 0)
	}
	raddr, err := parseRemoteIP(r)
	if err != nil {
		fail("unable to determine remote address: "+err.Error(), http.StatusInternalServerError)
		return
	}
	laddr, err := parseLocalIP(r)
	if err != nil {
		fail("unable to determine local address: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// HEAD too: UEFI HTTP boot firmware asks for the size of the image first.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		fail("method not allowed", http.StatusMethodNotAllowed)
		return
	}

	h.server.logger.Info().
		Str("path", r.RequestURI).
		Str("client", raddr.String()).
		Msg("incoming HTTP request")

	manifestRaddr := raddr
	// A spoofed request is someone else asking on the machine's behalf: it is
	// served but not recorded in the machine's events.
	spoofed := false
	spoofIPs, ok := r.URL.Query()["spoof"]
	if ok && len(spoofIPs[0]) > 0 {
		if h.server.authorization != "" && !h.server.isToken(r.Header.Get("Authorization")) {
			if ok, more := h.server.spoofRefusedLog.Allow(); ok {
				h.server.logger.Warn().Str("client", raddr.String()).Int("more_refused", more).
					Msg("spoofed request refused: wrong or no Authorization")
			}
			fail("Forbidden", http.StatusForbidden)
			return
		}
		spoofed = true
		manifestRaddr = net.ParseIP(spoofIPs[0])
		if manifestRaddr == nil {
			fail("unable to determine host address: invalid ip: "+spoofIPs[0], http.StatusBadRequest)
			return
		}
	}

	manifest := store.Effective(h.server.store, h.server.store.FindByIP(manifestRaddr))
	if manifest == nil {
		h.server.logger.Info().
			Str("path", r.RequestURI).
			Str("client", raddr.String()).
			Str("manifest_for", manifestRaddr.String()).
			Msg("no manifest for client")
		fail("no manifest for client: "+raddr.String(), http.StatusNotFound)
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
		fail(http.StatusText(status), status)
		if !spoofed {
			h.record(manifest.ID, r, raddr, "", status, 0, err)
		}
		return
	}

	h.server.logger.Trace().
		Interface("mount", file.Mount).
		Str("kind", string(file.Kind)).
		Msg("resolved request")

	rec := &statusRecorder{ResponseWriter: w, writeTimeout: h.server.writeTimeout}
	w = rec
	defer func() {
		// What is still buffered (and a chunked body's end) is written
		// after the handler returns: give it the time a write gets.
		rec.extendDeadline()
		// ReverseProxy panics with http.ErrAbortHandler when copying the
		// body fails; record that too, then let net/http handle the panic.
		p := recover()
		err := rec.err
		if p != nil && err == nil {
			err = fmt.Errorf("aborted: %v", p)
		}
		status := rec.status()
		if p != nil && rec.code == 0 {
			status = 0 // nothing was sent: the client got no status
		}
		event := h.server.logger.Info()
		msg := "transfer finished"
		if err != nil {
			event, msg = h.server.logger.Error().Err(err), "transfer failed"
		}
		event.
			Str("path", r.RequestURI).
			Str("client", raddr.String()).
			Str("manifest_for", manifestRaddr.String()).
			Str("kind", string(file.Kind)).
			Int("status", status).
			Int64("sent", rec.written).
			Msg(msg)
		h.server.Metrics.HTTPResponse(status)
		h.server.Metrics.Transfer("http", string(file.Kind), err == nil && status < 400, rec.written)
		if !spoofed {
			h.record(manifest.ID, r, raddr, file.Kind, status, rec.written, err)
		}
		if p != nil {
			panic(p)
		}
	}()
	if file.Kind == serve.KindProxy {
		// Resolve already validated the proxy URL, so the director cannot fail.
		director, _ := file.Mount.ProxyDirector()
		if h.server.authorization != "" {
			// The API token (sent for ?spoof=, or by mistake) is not the
			// upstream's to see; a machine's own credentials still go.
			direct := director
			director = func(out *http.Request) {
				direct(out)
				var keep []string
				for _, v := range out.Header.Values("Authorization") {
					if !h.server.isToken(v) {
						keep = append(keep, v)
					}
				}
				if keep == nil {
					out.Header.Del("Authorization")
				} else {
					out.Header["Authorization"] = keep
				}
			}
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		r = r.WithContext(ctx)
		rp := httputil.ReverseProxy{
			Director:  director,
			Transport: h.server.proxyTransport,
			// An upstream that stops sending mid-body ends the request.
			// (Not an upgraded connection's: ReverseProxy needs its body
			// writable, and copies it both ways itself. An upgraded
			// connection has no deadline, as before: only the connection
			// caps bound it.)
			ModifyResponse: func(resp *http.Response) error {
				if resp.StatusCode != http.StatusSwitchingProtocols {
					resp.Body = idle.NewReadCloser(resp.Body, h.server.proxyIdle, cancel)
				}
				return nil
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				rec.err = err // the default handler writes 502 but keeps no error
				w.WriteHeader(http.StatusBadGateway)
			},
		}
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
}

func (h Handler) record(manifestID string, r *http.Request, client net.IP, kind serve.Kind, status int, sent int64, err error) {
	fields := map[string]string{
		"path":   r.URL.Path,
		"status": strconv.Itoa(status),
		"sent":   strconv.FormatInt(sent, 10),
		"client": client.String(),
	}
	if kind != "" {
		fields["kind"] = string(kind)
	}
	if r.Method != http.MethodGet {
		fields["method"] = r.Method
	}
	if err != nil {
		fields["error"] = err.Error()
	}
	h.server.Events.Add(events.Event{Manifest: manifestID, Type: events.TypeHTTP, Message: r.URL.Path, Fields: fields})
}

// statusRecorder notes the status code, body size and first write error of a
// response.
type statusRecorder struct {
	http.ResponseWriter
	code    int
	written int64
	err     error

	writeTimeout time.Duration
}

func (s *statusRecorder) WriteHeader(code int) {
	// Informational responses (e.g. 103 Early Hints relayed by ReverseProxy)
	// precede the real status.
	if s.code == 0 && code >= 200 {
		s.code = code
	}
	// net/http writes a 1xx (103 Early Hints relayed from an upstream)
	// at once, possibly long after the request came in.
	s.extendDeadline()
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	s.extendDeadline()
	n, err := s.ResponseWriter.Write(b)
	s.written += int64(n)
	if err != nil && s.err == nil {
		s.err = err
	}
	return n, err
}

// ReadFrom copies in chunks through Write, not with sendfile, so that each
// chunk moves the write deadline on.
func (s *statusRecorder) ReadFrom(src io.Reader) (int64, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	// Copied in chunks through Write, not with the underlying writer's
	// ReadFrom (sendfile): each chunk moves the write deadline on, and one
	// sendfile call could not.
	buf := copyBufs.Get().(*[]byte)
	defer copyBufs.Put(buf)
	n, err := io.CopyBuffer(writeOnly{s}, src, *buf)
	if err != nil && s.err == nil {
		s.err = err // reading the source failed (Write keeps write errors)
	}
	return n, err
}

var copyBufs = sync.Pool{New: func() any { b := make([]byte, 32*1024); return &b }}

// writeOnly hides statusRecorder's ReadFrom from io.Copy.
type writeOnly struct{ s *statusRecorder }

func (w writeOnly) Write(b []byte) (int, error) { return w.s.Write(b) }

// extendDeadline gives the next write writeTimeout to complete: a client that
// stops reading is dropped then, while a slow one that keeps reading may take
// as long as a large image needs.
func (s *statusRecorder) extendDeadline() {
	if s.writeTimeout > 0 {
		_ = http.NewResponseController(s.ResponseWriter).SetWriteDeadline(time.Now().Add(s.writeTimeout))
	}
}

func (s *statusRecorder) status() int {
	if s.code == 0 {
		return http.StatusOK
	}
	return s.code
}

// Hijack is used by ReverseProxy for upgraded (101) connections, whose status
// line it then writes to the connection itself.
func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(s.ResponseWriter).Hijack()
	if err == nil && s.code == 0 {
		s.code = http.StatusSwitchingProtocols
	}
	return conn, rw, err
}

// Unwrap lets http.ResponseController (used by ReverseProxy to flush) reach the
// underlying writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }
