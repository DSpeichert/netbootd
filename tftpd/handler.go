package tftpd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/serve"
	"github.com/DSpeichert/netbootd/store"
	"github.com/pin/tftp"
)

func (server *Server) tftpReadHandler(filename string, rf io.ReaderFrom) error {
	raddr := rf.(tftp.OutgoingTransfer).RemoteAddr() // net.UDPAddr
	laddr := rf.(tftp.RequestPacketInfo).LocalIP()

	server.logger.Info().
		Str("path", filename).
		Str("client", raddr.IP.String()).
		Msg("new TFTP request")

	manifest := store.Effective(server.store, server.store.FindByIP(raddr.IP))
	if manifest != nil {
		if !server.acquire(raddr.IP.String()) {
			// Not recorded in the manifest's events: anyone can send
			// these with its address, and they would push the real ones
			// out.
			if ok, more := server.busyLog.Allow(); ok {
				server.logger.Warn().
					Str("path", filename).
					Str("client", raddr.IP.String()).
					Int("more_refused", more).
					Msg("too many transfers in progress")
			}
			server.Metrics.Transfer("tftp", "", false, 0)
			return errBusy
		}
		defer server.release(raddr.IP.String())
	}
	if manifest == nil {
		server.logger.Info().
			Str("path", filename).
			Str("client", raddr.IP.String()).
			Msg("no manifest for client")
		server.Metrics.Transfer("tftp", "", false, 0)
		return errors.New("no manifest for client: " + raddr.IP.String())
	}

	file, err := serve.Resolve(manifest, server.rootPath, serve.Request{
		Path:     filename,
		LocalIP:  laddr,
		RemoteIP: raddr.IP,
		HttpBaseUrl: &url.URL{
			Scheme: "http",
			Host:   net.JoinHostPort(laddr.String(), strconv.Itoa(server.hints.HttpPort)),
		},
		ApiBaseUrl: &url.URL{
			Scheme: "http",
			Host:   net.JoinHostPort(laddr.String(), strconv.Itoa(server.hints.ApiPort)),
		},
		SyslogHost: net.JoinHostPort(laddr.String(), strconv.Itoa(server.hints.SyslogPort)),
	})
	if err != nil {
		server.logger.Error().
			Err(err).
			Str("path", filename).
			Str("client", raddr.IP.String()).
			Msg("cannot serve request")
		server.record(manifest.ID, filename, "", 0, err)
		return clientError(err)
	}

	server.logger.Trace().
		Interface("mount", file.Mount).
		Str("kind", string(file.Kind)).
		Msg("resolved request")

	var body io.Reader
	if file.Kind == serve.KindProxy {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		resp, err := server.fetch(ctx, file.ProxyURL.String(), filename, raddr)
		if err != nil {
			server.logger.Error().
				Err(err).
				Str("url", file.ProxyURL.String()).
				Str("path", filename).
				Str("client", raddr.IP.String()).
				Msg("upstream request failed")
			server.record(manifest.ID, filename, file.Kind, 0, err)
			return clientError(err)
		}
		defer resp.Body.Close()
		// Use ContentLength, if provided, to set the tsize option
		if resp.ContentLength >= 0 {
			rf.(tftp.OutgoingTransfer).SetSize(resp.ContentLength)
		}
		idle := newIdleReader(resp.Body, server.proxyIdle, cancel)
		defer idle.stop()
		body = idle
	} else {
		defer file.Body.Close()
		rf.(tftp.OutgoingTransfer).SetSize(file.Size)
		body = file.Body
	}

	n, err := rf.ReadFrom(body)
	if err != nil {
		server.logger.Error().
			Err(err).
			Str("path", filename).
			Str("client", raddr.IP.String()).
			Int64("sent", n).
			Msg("transfer failed")
		server.record(manifest.ID, filename, file.Kind, n, err)
		return err
	}

	server.logger.Info().
		Str("path", filename).
		Str("client", raddr.IP.String()).
		Str("kind", string(file.Kind)).
		Int64("sent", n).
		Msg("transfer finished")
	server.record(manifest.ID, filename, file.Kind, n, nil)
	return nil
}

var errBusy = errors.New("server busy")

// idleReader cancels (the upstream request) when a Read has not returned for
// timeout, so an upstream that stops sending mid-body cannot hold the
// transfer open; a slow but steady one may take as long as it needs.
type idleReader struct {
	r     io.Reader
	timer *time.Timer
	d     time.Duration
}

func newIdleReader(r io.Reader, d time.Duration, cancel context.CancelFunc) *idleReader {
	return &idleReader{r: r, d: d, timer: time.AfterFunc(d, cancel)}
}

func (r *idleReader) stop() { r.timer.Stop() }

func (r *idleReader) Read(p []byte) (int, error) {
	r.timer.Reset(r.d)
	n, err := r.r.Read(p)
	r.timer.Reset(r.d)
	return n, err
}

// clientError is what a TFTP client is told: the error details (host paths,
// template errors) stay in the log.
func clientError(err error) error {
	switch {
	case errors.Is(err, serve.ErrNotFound):
		return errors.New("file not found")
	case errors.Is(err, serve.ErrForbidden):
		return errors.New("access violation")
	case errors.Is(err, errBusy):
		return errBusy
	default:
		return errors.New("server error")
	}
}

func (server *Server) record(manifestID, filename string, kind serve.Kind, sent int64, err error) {
	server.Metrics.Transfer("tftp", string(kind), err == nil, sent)
	fields := map[string]string{"path": filename, "sent": strconv.FormatInt(sent, 10)}
	if kind != "" {
		fields["kind"] = string(kind)
	}
	if err != nil {
		fields["error"] = err.Error()
	}
	server.Events.Add(events.Event{Manifest: manifestID, Type: events.TypeTFTP, Message: filename, Fields: fields})
}

// fetch GETs a proxy mount's upstream URL on behalf of a TFTP client.
// The request ends with ctx; the transport bounds connecting and waiting for
// the response headers.
func (server *Server) fetch(ctx context.Context, proxyURL, filename string, raddr net.UDPAddr) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", proxyURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Add("X-Forwarded-For", raddr.IP.String())
	req.Header.Add("X-TFTP-Port", fmt.Sprintf("%d", raddr.Port))
	req.Header.Add("X-TFTP-File", filename)
	resp, err := server.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: upstream returned %s", serve.ErrNotFound, resp.Status)
		}
		return nil, fmt.Errorf("HTTP request error: %s", resp.Status)
	}
	return resp, nil
}
